package anna

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"strings"
)

var errTarMemberNotFound = errors.New("tar member not found")

// tarMemberMatcher matches tar member paths against the expected path derived
// from a record's server_path.
type tarMemberMatcher struct {
	candidates []string
}

func newTarMemberMatcher(searchPath, serverPath string) tarMemberMatcher {
	candidates := make([]string, 0, 3)
	add := func(p string) {
		p = normalizeTarPath(p)
		if p == "" {
			return
		}
		for _, existing := range candidates {
			if existing == p {
				return
			}
		}
		candidates = append(candidates, p)
	}

	add(searchPath)
	add(path.Base(strings.ReplaceAll(searchPath, "\\", "/")))
	add(serverPath)
	return tarMemberMatcher{candidates: candidates}
}

func (m tarMemberMatcher) Match(memberPath string) bool {
	name := normalizeTarPath(memberPath)
	if name == "" {
		return false
	}
	for _, candidate := range m.candidates {
		if name == candidate || strings.HasSuffix(name, "/"+candidate) {
			return true
		}
	}
	return false
}

func (m tarMemberMatcher) Candidates() []string {
	return append([]string(nil), m.candidates...)
}

func (m tarMemberMatcher) BaseNames() []string {
	bases := make([]string, 0, len(m.candidates))
	for _, candidate := range m.candidates {
		base := path.Base(candidate)
		if base == "" || base == "." || base == "/" {
			continue
		}
		found := false
		for _, existing := range bases {
			if existing == base {
				found = true
				break
			}
		}
		if !found {
			bases = append(bases, base)
		}
	}
	return bases
}

func normalizeTarPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimLeft(p, "/")
	for strings.HasPrefix(p, "./") {
		p = strings.TrimPrefix(p, "./")
	}
	p = path.Clean(p)
	if p == "." {
		return ""
	}
	return strings.TrimPrefix(p, "/")
}

type tarScanResult struct {
	Member     *tarMember
	Members    []TarIndexMember
	NextOffset int64
	Complete   bool
}

// scanTar scans tar headers using archive/tar over the seekable reader.
// archive/tar uses Seek to skip member payloads when the reader implements
// io.Seeker, so only headers (and metadata/trailer bytes) are read instead of
// streaming the whole archive.
func scanTar(ctx context.Context, r io.ReadSeeker, startOffset int64, match func(string) bool) (*tarScanResult, error) {
	archiveSize, err := r.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, fmt.Errorf("failed to determine tar archive size: %w", err)
	}
	if archiveSize < 0 || startOffset < 0 || startOffset > archiveSize {
		return nil, fmt.Errorf("invalid tar scan offset %d for archive size %d", startOffset, archiveSize)
	}
	if _, err := r.Seek(startOffset, io.SeekStart); err != nil {
		return nil, fmt.Errorf("failed to seek to tar offset %d: %w", startOffset, err)
	}

	tr := tar.NewReader(r)
	result := &tarScanResult{NextOffset: startOffset}

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		hdr, err := tr.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				result.Complete = true
				result.NextOffset = archiveSize
				return result, nil
			}
			if !errors.Is(err, tar.ErrInsecurePath) || hdr == nil {
				return nil, fmt.Errorf("failed to read tar header: %w", err)
			}
		}

		if hdr.Size < 0 {
			return nil, fmt.Errorf("tar member %s has invalid size %d", hdr.Name, hdr.Size)
		}
		offset, err := r.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, fmt.Errorf("failed to determine tar member offset: %w", err)
		}
		if offset < 0 {
			return nil, fmt.Errorf("tar member %s has invalid offset %d", hdr.Name, offset)
		}
		paddedSize, ok := paddedTarSize(hdr.Size)
		if !ok {
			return nil, fmt.Errorf("tar member %s size overflows", hdr.Name)
		}
		nextOffset := offset + paddedSize
		if nextOffset < offset || nextOffset > archiveSize {
			return nil, fmt.Errorf("tar member %s extends beyond archive", hdr.Name)
		}
		result.NextOffset = nextOffset

		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeRegA, tar.TypeCont:
		default:
			continue
		}

		name := normalizeTarPath(hdr.Name)
		if name == "" {
			continue
		}
		result.Members = append(result.Members, TarIndexMember{Name: name, Offset: offset, Size: hdr.Size})
		if match(name) {
			result.Member = &result.Members[len(result.Members)-1]
			return result, nil
		}
	}
}

// findTarMember scans tar headers from the beginning and returns the first
// regular file matched by match.
func findTarMember(ctx context.Context, r io.ReadSeeker, match func(string) bool) (*tarMember, error) {
	result, err := scanTar(ctx, r, 0, match)
	if err != nil {
		return nil, err
	}
	if result.Member == nil {
		return nil, errTarMemberNotFound
	}
	return result.Member, nil
}

func paddedTarSize(size int64) (int64, bool) {
	if size < 0 || size > math.MaxInt64-(tarBlockSize-1) {
		return 0, false
	}
	return (size + tarBlockSize - 1) / tarBlockSize * tarBlockSize, true
}

const tarBlockSize = 512
