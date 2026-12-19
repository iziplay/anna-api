package anna

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type memoryTarIndexStore struct {
	mu      sync.Mutex
	states  map[string]TarIndexState
	members map[string]map[string]TarIndexMember
	opens   int
	saves   int
}

func newMemoryTarIndexStore() *memoryTarIndexStore {
	return &memoryTarIndexStore{
		states:  make(map[string]TarIndexState),
		members: make(map[string]map[string]TarIndexMember),
	}
}

func (s *memoryTarIndexStore) key(btih, tarPath string) string {
	return btih + "\x00" + tarPath
}

func (s *memoryTarIndexStore) LookupTarMember(_ context.Context, btih, tarPath string, candidates, _ []string) (*TarIndexMember, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	members := s.members[s.key(btih, tarPath)]
	for _, candidate := range candidates {
		for _, member := range members {
			if member.Name == candidate {
				copy := member
				return &copy, nil
			}
		}
	}
	for _, candidate := range candidates {
		for _, member := range members {
			if strings.HasSuffix(member.Name, "/"+candidate) {
				copy := member
				return &copy, nil
			}
		}
	}
	return nil, nil
}

func (s *memoryTarIndexStore) GetTarIndex(_ context.Context, btih, tarPath string) (*TarIndexState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, ok := s.states[s.key(btih, tarPath)]
	if !ok {
		return nil, nil
	}
	copy := state
	return &copy, nil
}

func (s *memoryTarIndexStore) SaveTarIndex(_ context.Context, btih, tarPath string, state TarIndexState, members []TarIndexMember) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saves++
	key := s.key(btih, tarPath)
	if s.members[key] == nil {
		s.members[key] = make(map[string]TarIndexMember)
	}
	for _, member := range members {
		s.members[key][member.Name] = member
	}
	s.states[key] = state
	return nil
}

func buildIndexTar(t *testing.T) []byte {
	t.Helper()
	entries := []struct {
		name string
		data []byte
	}{
		{"first", bytes.Repeat([]byte("f"), 4096)},
		{"22401149", []byte("target-epub")},
		{"later", bytes.Repeat([]byte("l"), 2048)},
		{"22409999", []byte("later-epub")},
	}
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, entry := range entries {
		require.NoError(t, w.WriteHeader(&tar.Header{
			Name:     entry.name,
			Mode:     0644,
			Size:     int64(len(entry.data)),
			Typeflag: tar.TypeReg,
			Format:   tar.FormatUSTAR,
		}))
		_, err := w.Write(entry.data)
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	return buf.Bytes()
}

type trackingReadSeeker struct {
	r         *bytes.Reader
	readBytes int64
	seekStart []int64
}

func (t *trackingReadSeeker) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	t.readBytes += int64(n)
	return n, err
}

func (t *trackingReadSeeker) Seek(offset int64, whence int) (int64, error) {
	if whence == io.SeekStart {
		t.seekStart = append(t.seekStart, offset)
	}
	return t.r.Seek(offset, whence)
}

func TestLocateTarMemberCachesAndResumes(t *testing.T) {
	archive := buildIndexTar(t)
	store := newMemoryTarIndexStore()
	var readers []*trackingReadSeeker
	open := func() (io.ReadSeeker, func(), error) {
		r := &trackingReadSeeker{r: bytes.NewReader(archive)}
		readers = append(readers, r)
		return r, func() {}, nil
	}

	matcher := newTarMemberMatcher("base/22401149", "g1/zlib2/base/22401149")
	member, err := locateTarMember(context.Background(), store, "btih1", "archive.tar", int64(len(archive)), open, matcher)
	require.NoError(t, err)
	assert.Equal(t, "22401149", member.Name)
	assert.Equal(t, "target-epub", string(archive[member.Offset:member.Offset+member.Size]))
	require.Len(t, readers, 1)
	assert.Equal(t, []int64{0}, readers[0].seekStart)

	stateKey := store.key("btih1", "archive.tar")
	state := store.states[stateKey]
	assert.False(t, state.Complete)
	assert.Greater(t, state.NextOffset, member.Offset+member.Size)
	assert.Contains(t, store.members[stateKey], "first")
	assert.Contains(t, store.members[stateKey], "22401149")
	assert.NotContains(t, store.members[stateKey], "later")

	// Same member is served from cache without opening or scanning the tar.
	member, err = locateTarMember(context.Background(), store, "btih1", "archive.tar", int64(len(archive)), open, matcher)
	require.NoError(t, err)
	assert.Equal(t, "22401149", member.Name)
	assert.Len(t, readers, 1)

	// A later member resumes scanning from the persisted cursor.
	laterMatcher := newTarMemberMatcher("base/22409999", "g1/zlib2/base/22409999")
	member, err = locateTarMember(context.Background(), store, "btih1", "archive.tar", int64(len(archive)), open, laterMatcher)
	require.NoError(t, err)
	assert.Equal(t, "22409999", member.Name)
	require.Len(t, readers, 2)
	require.NotEmpty(t, readers[1].seekStart)
	assert.Equal(t, state.NextOffset, readers[1].seekStart[len(readers[1].seekStart)-1])
	assert.Contains(t, store.members[stateKey], "later")
	assert.Contains(t, store.members[stateKey], "22409999")

	// Scanning past the last member marks the index complete.
	missingMatcher := newTarMemberMatcher("base/missing", "g1/zlib2/base/missing")
	_, err = locateTarMember(context.Background(), store, "btih1", "archive.tar", int64(len(archive)), open, missingMatcher)
	assert.ErrorIs(t, err, errTarMemberNotFound)
	require.Len(t, readers, 3)
	assert.True(t, store.states[stateKey].Complete)

	// Complete index misses do not open the tar again.
	_, err = locateTarMember(context.Background(), store, "btih1", "archive.tar", int64(len(archive)), open, missingMatcher)
	assert.ErrorIs(t, err, errTarMemberNotFound)
	assert.Len(t, readers, 3)
}

func TestLocateTarMemberIgnoresStaleState(t *testing.T) {
	archive := buildIndexTar(t)
	store := newMemoryTarIndexStore()
	store.states[store.key("btih1", "archive.tar")] = TarIndexState{
		TarSize:    int64(len(archive)) + 123,
		NextOffset: 123,
		Complete:   true,
	}

	opens := 0
	open := func() (io.ReadSeeker, func(), error) {
		opens++
		return bytes.NewReader(archive), func() {}, nil
	}
	matcher := newTarMemberMatcher("base/22401149", "g1/zlib2/base/22401149")
	member, err := locateTarMember(context.Background(), store, "btih1", "archive.tar", int64(len(archive)), open, matcher)
	require.NoError(t, err)
	assert.Equal(t, "22401149", member.Name)
	assert.Equal(t, 1, opens)
	state := store.states[store.key("btih1", "archive.tar")]
	assert.Equal(t, int64(len(archive)), state.TarSize)
	assert.False(t, state.Complete)
}

func TestLocateTarMemberWithoutStoreWorks(t *testing.T) {
	archive := buildIndexTar(t)
	opens := 0
	open := func() (io.ReadSeeker, func(), error) {
		opens++
		return bytes.NewReader(archive), func() {}, nil
	}
	matcher := newTarMemberMatcher("base/22401149", "g1/zlib2/base/22401149")
	member, err := locateTarMember(context.Background(), nil, "", "archive.tar", int64(len(archive)), open, matcher)
	require.NoError(t, err)
	assert.Equal(t, "22401149", member.Name)
	assert.Equal(t, 1, opens)
}

func TestScanTarFromNonZeroOffset(t *testing.T) {
	archive := buildIndexTar(t)
	first, err := findTarMember(context.Background(), bytes.NewReader(archive), func(name string) bool {
		return name == "22401149"
	})
	require.NoError(t, err)
	nextOffset := first.Offset + 512 // "target-epub" is 11 bytes, padded to 512

	result, err := scanTar(context.Background(), bytes.NewReader(archive), nextOffset, func(name string) bool {
		return name == "22409999"
	})
	require.NoError(t, err)
	require.NotNil(t, result.Member)
	assert.Equal(t, "22409999", result.Member.Name)
}

func TestTarMatcherBaseNames(t *testing.T) {
	matcher := newTarMemberMatcher(
		"pilimi-zlib2-22400000-22433982/22401149",
		"g1/zlib2/pilimi-zlib2-22400000-22433982/22401149",
	)
	assert.Equal(t, []string{"22401149"}, matcher.BaseNames())
}
