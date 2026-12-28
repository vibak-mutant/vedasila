package store

import (
	"context"
	"fmt"
)

// ClearMarker counts the clears of an index which several instances share, and
// remembers for which of them all sources have been read since.
type ClearMarker interface {
	// ClearState returns the number of the last clear, zero before the first
	// one, and the number of the last one after which the index was rebuilt.
	ClearState(ctx context.Context) (cleared, rebuilt int64, err error)
	// MarkRebuilt records that every source was read after the given clear. It
	// does nothing if the index has been cleared again since.
	MarkRebuilt(ctx context.Context, cleared int64) error
}

// Usable reports whether an instance may serve from the index: it can be
// searched or, where an empty index is allowed, everything has been read since
// the last clear.
func Usable(ctx context.Context, index interface {
	ClearMarker
	HasSearchableRows(ctx context.Context) (bool, error)
}, emptyAllowed bool) (bool, error) {
	searchable, err := index.HasSearchableRows(ctx)
	if err != nil || searchable || !emptyAllowed {
		return searchable, err
	}
	cleared, rebuilt, err := index.ClearState(ctx)
	return err == nil && cleared == rebuilt, err
}

// The markers are rows of the key and value table of the schema, so that no
// migration is needed and earlier releases ignore them.
const (
	countClear = `INSERT INTO embedding_cache_meta AS m (key, value) VALUES ('index_cleared', '1')
		ON CONFLICT (key) DO UPDATE SET value = (m.value::bigint + 1)::text`
	readClears = `SELECT
		COALESCE((SELECT value::bigint FROM embedding_cache_meta WHERE key = 'index_cleared'), 0),
		COALESCE((SELECT value::bigint FROM embedding_cache_meta WHERE key = 'index_rebuilt'), 0)`
	// A later mark is never replaced by a late one of an earlier clear.
	markRebuilt = `INSERT INTO embedding_cache_meta AS m (key, value)
		SELECT 'index_rebuilt', value FROM embedding_cache_meta WHERE key = 'index_cleared' AND value::bigint = $1
		ON CONFLICT (key) DO UPDATE SET value = GREATEST(m.value::bigint, excluded.value::bigint)::text`
)

func (s *PgvectorStore) ClearState(ctx context.Context) (cleared, rebuilt int64, err error) {
	if err = s.pool.QueryRow(ctx, readClears).Scan(&cleared, &rebuilt); err != nil {
		return 0, 0, fmt.Errorf("read clear markers: %w", err)
	}
	return cleared, rebuilt, nil
}

func (s *PgvectorStore) MarkRebuilt(ctx context.Context, cleared int64) error {
	if _, err := s.pool.Exec(ctx, markRebuilt, cleared); err != nil {
		return fmt.Errorf("mark index rebuilt: %w", err)
	}
	return nil
}

func (s *MemoryStore) ClearState(context.Context) (cleared, rebuilt int64, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cleared, s.rebuilt, nil
}

func (s *MemoryStore) MarkRebuilt(_ context.Context, cleared int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cleared == s.cleared {
		s.rebuilt = cleared
	}
	return nil
}
