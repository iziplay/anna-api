package anna

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
)

var errTarMemberNotFound = errors.New("tar member not found")

// tarMember describes a regular file stored inside a tar archive.
type tarMember struct {
	Name   string
	Offset int64 // Offset of the file contents relative to the start of the tar archive.
	Size   int64
}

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

// findTarMember scans tar headers using archive/tar over the seekable reader.
// archive/tar uses Seek to skip member payloads when the reader implements
// io.Seeker, so only headers (and metadata/trailer bytes) are read instead of
// streaming the whole archive.
func findTarMember(ctx context.Context, r io.ReadSeeker, match func(string) bool) (*tarMember, error) {
	tr := tar.NewReader(r)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		hdr, err := tr.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, errTarMemberNotFound
			}
			if !errors.Is(err, tar.ErrInsecurePath) || hdr == nil {
				return nil, fmt.Errorf("failed to read tar header: %w", err)
			}
		}

		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeRegA, tar.TypeCont:
		default:
			continue
		}
		if !match(hdr.Name) {
			continue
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
		return &tarMember{Name: hdr.Name, Offset: offset, Size: hdr.Size}, nil
	}
}
