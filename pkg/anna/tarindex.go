package anna

import (
	"context"
	"io"
	"log/slog"
	"sync"
)

// TarIndexMember is a regular file member discovered inside a torrent's tar archive.
type TarIndexMember struct {
	Name   string
	Offset int64
	Size   int64
}

// tarMember is kept as an alias for the internal tar scanning code.
type tarMember = TarIndexMember

// TarIndexState tracks how far a tar archive has been scanned.
type TarIndexState struct {
	TarSize    int64
	NextOffset int64
	Complete   bool
}

// TarIndexStore persists tar member offsets so future downloads can skip
// scanning tar headers over the torrent.
type TarIndexStore interface {
	LookupTarMember(ctx context.Context, btih, tarPath string, candidates, baseNames []string) (*TarIndexMember, error)
	GetTarIndex(ctx context.Context, btih, tarPath string) (*TarIndexState, error)
	SaveTarIndex(ctx context.Context, btih, tarPath string, state TarIndexState, members []TarIndexMember) error
}

var (
	tarIndexStore TarIndexStore
	tarIndexLocks sync.Map
)

// SetTarIndexStore configures the database-backed tar index cache.
func SetTarIndexStore(store TarIndexStore) {
	tarIndexStore = store
}

func getTarIndexStore() TarIndexStore {
	return tarIndexStore
}

func lockTarIndexCache(key string) func() {
	value, _ := tarIndexLocks.LoadOrStore(key, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

type tarReaderOpener func() (io.ReadSeeker, func(), error)

func locateTarMember(
	ctx context.Context,
	store TarIndexStore,
	btih, tarPath string,
	tarSize int64,
	open tarReaderOpener,
	matcher tarMemberMatcher,
) (*tarMember, error) {
	if store == nil || btih == "" {
		return scanTarForMember(ctx, open, 0, matcher)
	}

	member, err := lookupCachedTarMember(ctx, store, btih, tarPath, tarSize, matcher)
	if err != nil {
		slog.Warn("Failed to read tar index cache, scanning archive", "btih", btih, "tar", tarPath, "error", err)
		return scanTarForMember(ctx, open, 0, matcher)
	}
	if member != nil {
		slog.Info("Found file in tar index cache", "btih", btih, "tar", tarPath, "member", member.Name)
		return member, nil
	}

	unlock := lockTarIndexCache(btih + "\x00" + tarPath)
	defer unlock()

	// Another download may have advanced the index while we waited for the lock.
	member, err = lookupCachedTarMember(ctx, store, btih, tarPath, tarSize, matcher)
	if err != nil {
		slog.Warn("Failed to read tar index cache, scanning archive", "btih", btih, "tar", tarPath, "error", err)
		return scanTarForMember(ctx, open, 0, matcher)
	}
	if member != nil {
		slog.Info("Found file in tar index cache", "btih", btih, "tar", tarPath, "member", member.Name)
		return member, nil
	}

	state, err := store.GetTarIndex(ctx, btih, tarPath)
	if err != nil {
		slog.Warn("Failed to get tar index state, scanning archive", "btih", btih, "tar", tarPath, "error", err)
		return scanTarForMember(ctx, open, 0, matcher)
	}
	if state != nil && (state.TarSize != tarSize || state.NextOffset < 0 || state.NextOffset > tarSize) {
		slog.Warn("Ignoring stale tar index state, scanning archive from start", "btih", btih, "tar", tarPath, "cached_size", state.TarSize, "actual_size", tarSize, "next_offset", state.NextOffset)
		state = nil
	}
	if state != nil && state.Complete {
		return nil, errTarMemberNotFound
	}

	startOffset := int64(0)
	if state != nil {
		startOffset = state.NextOffset
	}
	slog.Info("Scanning tar archive", "btih", btih, "tar", tarPath, "start_offset", startOffset)

	reader, closeFn, err := open()
	if err != nil {
		return nil, err
	}
	result, err := scanTar(ctx, reader, startOffset, matcher.Match)
	closeFn()
	if err != nil {
		return nil, err
	}

	state = &TarIndexState{
		TarSize:    tarSize,
		NextOffset: result.NextOffset,
		Complete:   result.Complete,
	}
	if err := store.SaveTarIndex(ctx, btih, tarPath, *state, result.Members); err != nil {
		slog.Warn("Failed to save tar index, continuing without cache", "btih", btih, "tar", tarPath, "error", err)
	}

	if result.Member == nil {
		return nil, errTarMemberNotFound
	}
	return result.Member, nil
}

func lookupCachedTarMember(
	ctx context.Context,
	store TarIndexStore,
	btih, tarPath string,
	tarSize int64,
	matcher tarMemberMatcher,
) (*tarMember, error) {
	member, err := store.LookupTarMember(ctx, btih, tarPath, matcher.Candidates(), matcher.BaseNames())
	if err != nil || member == nil {
		return member, err
	}
	if !matcher.Match(member.Name) ||
		member.Offset < 0 ||
		member.Size < 0 ||
		member.Offset > tarSize ||
		member.Size > tarSize-member.Offset {
		slog.Warn("Ignoring invalid cached tar member", "btih", btih, "tar", tarPath, "member", member.Name, "offset", member.Offset, "size", member.Size)
		return nil, nil
	}
	return member, nil
}

func scanTarForMember(ctx context.Context, open tarReaderOpener, startOffset int64, matcher tarMemberMatcher) (*tarMember, error) {
	reader, closeFn, err := open()
	if err != nil {
		return nil, err
	}
	defer closeFn()

	result, err := scanTar(ctx, reader, startOffset, matcher.Match)
	if err != nil {
		return nil, err
	}
	if result.Member == nil {
		return nil, errTarMemberNotFound
	}
	return result.Member, nil
}
