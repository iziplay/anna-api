package anna

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func buildTar(t *testing.T, format tar.Format, entries map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for name, data := range entries {
		hdr := &tar.Header{
			Name:     name,
			Mode:     0644,
			Size:     int64(len(data)),
			Typeflag: tar.TypeReg,
			Format:   format,
		}
		require.NoError(t, w.WriteHeader(hdr))
		_, err := w.Write(data)
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	return buf.Bytes()
}

func TestFindTarMemberSkipsPayloadsAndReadsTarget(t *testing.T) {
	target := []byte("epub contents for 22401149")
	archive := buildTar(t, tar.FormatUSTAR, map[string][]byte{
		"other-book":        bytes.Repeat([]byte("x"), 128*1024),
		"22401149":          target,
		"second/other-file": []byte("later"),
	})

	member, err := findTarMember(context.Background(), bytes.NewReader(archive), func(name string) bool {
		return name == "22401149"
	})
	require.NoError(t, err)
	require.NotNil(t, member)
	assert.Equal(t, "22401149", member.Name)
	assert.Equal(t, int64(len(target)), member.Size)
	assert.NotEqual(t, int64(0), member.Offset)

	reader := bytes.NewReader(archive)
	_, err = reader.Seek(member.Offset, io.SeekStart)
	require.NoError(t, err)
	data := make([]byte, member.Size)
	_, err = io.ReadFull(reader, data)
	require.NoError(t, err)
	assert.Equal(t, target, data)
}

type countingReadSeeker struct {
	r     io.ReadSeeker
	bytes int64
}

func (c *countingReadSeeker) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.bytes += int64(n)
	return n, err
}

func (c *countingReadSeeker) Seek(offset int64, whence int) (int64, error) {
	return c.r.Seek(offset, whence)
}

func TestFindTarMemberDoesNotReadSkippedPayloads(t *testing.T) {
	archive := buildTar(t, tar.FormatUSTAR, map[string][]byte{
		"large-skipped-member": bytes.Repeat([]byte("x"), 4*1024*1024),
		"target":               []byte("target-data"),
	})
	reader := &countingReadSeeker{r: bytes.NewReader(archive)}

	member, err := findTarMember(context.Background(), reader, func(name string) bool {
		return name == "target"
	})
	require.NoError(t, err)
	assert.Equal(t, "target", member.Name)
	// archive/tar seeks over the payload rather than reading the 4 MiB member.
	assert.Less(t, reader.bytes, int64(64*1024))
}

func TestFindTarMemberSupportsPAXAndGNUCompactLongNames(t *testing.T) {
	longName := strings.Repeat("directory/", 15) + "book.epub"
	data := []byte("long-name-book")

	for _, tc := range []struct {
		name   string
		format tar.Format
	}{
		{name: "pax", format: tar.FormatPAX},
		{name: "gnu", format: tar.FormatGNU},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := buildTar(t, tc.format, map[string][]byte{
				"short":  []byte("skip me"),
				longName: data,
				"after":  []byte("after"),
			})

			member, err := findTarMember(context.Background(), bytes.NewReader(archive), func(name string) bool {
				return name == longName
			})
			require.NoError(t, err)
			assert.Equal(t, longName, member.Name)
			assert.Equal(t, int64(len(data)), member.Size)
		})
	}
}

func TestFindTarMemberNotFoundAndContextCancellation(t *testing.T) {
	archive := buildTar(t, tar.FormatUSTAR, map[string][]byte{
		"other": []byte("data"),
	})

	_, err := findTarMember(context.Background(), bytes.NewReader(archive), func(string) bool { return false })
	assert.ErrorIs(t, err, errTarMemberNotFound)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = findTarMember(ctx, bytes.NewReader(archive), func(string) bool { return true })
	assert.ErrorIs(t, err, context.Canceled)
}

func TestFindTarMemberRejectsInvalidHeader(t *testing.T) {
	archive := make([]byte, 1024)
	// Not all-zero, so it is treated as a header and fails the checksum check.
	archive[0] = 'x'
	_, err := findTarMember(context.Background(), bytes.NewReader(archive), func(string) bool { return true })
	require.Error(t, err)
	assert.False(t, errors.Is(err, errTarMemberNotFound))
}

func TestTarMemberMatcher(t *testing.T) {
	serverPath := "g1/zlib2/pilimi-zlib2-22400000-22433982/22401149"
	torrentName := "pilimi-zlib2-22400000-22433982.torrent"
	searchPath := buildSearchPath(serverPath, torrentName)
	assert.Equal(t, "pilimi-zlib2-22400000-22433982/22401149", searchPath)

	matcher := newTarMemberMatcher(searchPath, serverPath)
	assert.True(t, matcher.Match("22401149"))
	assert.True(t, matcher.Match("./22401149"))
	assert.True(t, matcher.Match("pilimi-zlib2-22400000-22433982/22401149"))
	assert.True(t, matcher.Match("/pilimi-zlib2-22400000-22433982/22401149"))
	assert.True(t, matcher.Match("prefix/pilimi-zlib2-22400000-22433982/22401149"))
	assert.True(t, matcher.Match(serverPath))
	assert.False(t, matcher.Match("224011490"))
	assert.False(t, matcher.Match("other/22401149-old"))
	assert.False(t, matcher.Match(""))
}

func TestTarMemberMatcherPreservesZlib3Path(t *testing.T) {
	serverPath := "g5/zlib3/annas_archive_data__aacid__zlib3_files__20230808T172128Z--20230808T172129Z/aacid__zlib3_files__20230808T172128Z__abc"
	torrentName := "annas_archive_data__aacid__zlib3_files__20230808T172128Z--20230808T172129Z.torrent"
	searchPath := buildSearchPath(serverPath, torrentName)
	require.Equal(t, "annas_archive_data__aacid__zlib3_files__20230808T172128Z--20230808T172129Z/aacid__zlib3_files__20230808T172128Z__abc", searchPath)

	matcher := newTarMemberMatcher(searchPath, serverPath)
	assert.True(t, matcher.Match(searchPath))
	assert.True(t, matcher.Match("prefix/"+searchPath))
	assert.True(t, matcher.Match("aacid__zlib3_files__20230808T172128Z__abc"))
	assert.False(t, matcher.Match("aacid__zlib3_files__20230808T172128Z__other"))
}

func TestReadTarMemberDataProgressAndLimits(t *testing.T) {
	tracker := newDownloadTracker()
	data := bytes.Repeat([]byte("a"), 600*1024)
	got, err := readTarMemberData(context.Background(), bytes.NewReader(data), int64(len(data)), tracker)
	require.NoError(t, err)
	assert.Equal(t, data, got)

	tracker.mu.RLock()
	progress := tracker.progress
	tracker.mu.RUnlock()
	assert.Equal(t, int64(len(data)), progress.BytesCompleted)
	assert.Equal(t, int64(len(data)), progress.TotalBytes)
	assert.Equal(t, 100.0, progress.Percent)

	_, err = readTarMemberData(context.Background(), bytes.NewReader(data[:10]), int64(len(data)), newDownloadTracker())
	require.Error(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond)
	_, err = readTarMemberData(ctx, bytes.NewReader(data), int64(len(data)), newDownloadTracker())
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}
