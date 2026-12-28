package store

import (
	"context"
	"crypto/rand"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// SourcePollState describes the last fully successful poll of one source.
// A zero time denotes missing history. A confirmed corpus can be empty.
type SourcePollState struct {
	LastSuccess time.Time
	LastChange  time.Time
	Documents   int
}

// SourcePollReader reads the latest confirmed snapshot of a source.
type SourcePollReader interface {
	ReadSourcePoll(ctx context.Context, repo string) (SourcePollState, error)
}

// SourcePollRecorder records the completed poll of the source it was bound to.
type SourcePollRecorder func(ctx context.Context, fingerprint string, documents int) (SourcePollState, error)

// SourcePollLocker acquires a repo lock with a recorder bound to that session.
// Call the recorder before releasing the lock.
type SourcePollLocker interface {
	TryLockSourcePoll(ctx context.Context, repo string) (release func(), record SourcePollRecorder, acquired bool, err error)
}

// ErrSourcePollOutcomeUnknown means a COMMIT reply was lost and subsequent
// reads could not establish whether this exact confirmation was committed.
var ErrSourcePollOutcomeUnknown = errors.New("source poll status commit outcome unknown")

var errSourcePollReleased = errors.New("source poll lock already released")

// TryLockSourcePoll serializes status writes on the same PostgreSQL session
// that holds the repo lock. A lost session cannot confirm an older snapshot
// after a second indexer acquires the lock and completes another poll.
func (s *PgvectorStore) TryLockSourcePoll(ctx context.Context, repo string) (func(), SourcePollRecorder, bool, error) {
	conn, release, acquired, err := s.tryLockRepo(ctx, repo)
	if !acquired {
		return nil, nil, false, err
	}
	// pgx.Conn cannot run the status query and release the lock concurrently.
	var mu sync.Mutex
	released := false
	unlock := func() {
		mu.Lock()
		defer mu.Unlock()
		released = true
		release()
	}
	record := func(ctx context.Context, fingerprint string, documents int) (SourcePollState, error) {
		mu.Lock()
		defer mu.Unlock()
		if released {
			return SourcePollState{}, errSourcePollReleased
		}
		return recordSourcePoll(ctx, conn, repo, fingerprint, documents)
	}
	return unlock, record, true, nil
}

func recordSourcePoll(ctx context.Context, conn *pgx.Conn, repo, fingerprint string, documents int) (SourcePollState, error) {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return SourcePollState{}, err
	}
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()
	attemptID := rand.Text()
	state, err := writeSourcePoll(ctx, tx, attemptID, repo, fingerprint, documents)
	if err != nil {
		return SourcePollState{}, err
	}
	if err := commitSourcePoll(ctx, tx, conn.Config(), attemptID); err != nil {
		return SourcePollState{}, err
	}
	return state, nil
}

func writeSourcePoll(ctx context.Context, tx pgx.Tx, attemptID, repo, fingerprint string, documents int) (SourcePollState, error) {
	state, err := scanSourcePoll(tx.QueryRow(ctx, `
		INSERT INTO source_poll_state (repo, fingerprint, last_success, documents)
		VALUES ($1, $2, clock_timestamp(), $3)
		ON CONFLICT (repo) DO UPDATE SET
			last_success = GREATEST(source_poll_state.last_success + INTERVAL '1 microsecond', excluded.last_success),
			last_change = CASE WHEN source_poll_state.fingerprint <> excluded.fingerprint
				THEN GREATEST(source_poll_state.last_success + INTERVAL '1 microsecond', excluded.last_success)
				ELSE source_poll_state.last_change END,
			fingerprint = excluded.fingerprint,
			documents = excluded.documents
		RETURNING last_success, last_change, documents`, repo, fingerprint, documents))
	if err != nil {
		return SourcePollState{}, err
	}
	// The receipt and the snapshot commit together. Collect old receipts from
	// all repos, including those since removed from configuration. Parallel
	// polls can each collect a bounded batch without locking the same rows.
	if _, err := tx.Exec(ctx, `
		WITH expired AS (
			SELECT attempt_id FROM source_poll_receipts
			WHERE confirmed_at < statement_timestamp() - INTERVAL '15 minutes'
			ORDER BY confirmed_at LIMIT 256 FOR UPDATE SKIP LOCKED
		)
		DELETE FROM source_poll_receipts r USING expired WHERE r.attempt_id = expired.attempt_id`); err != nil {
		return SourcePollState{}, err
	}
	if _, err := tx.Exec(ctx, "INSERT INTO source_poll_receipts (attempt_id) VALUES ($1)", attemptID); err != nil {
		return SourcePollState{}, err
	}
	return state, nil
}

func commitSourcePoll(ctx context.Context, tx pgx.Tx, config *pgx.ConnConfig, attemptID string) error {
	if err := ctx.Err(); err != nil {
		return err // COMMIT was never sent.
	}
	err := tx.Commit(ctx)
	if err == nil || errors.Is(err, pgx.ErrTxCommitRollback) {
		return err
	}
	if pgconn.SafeToRetry(err) {
		return err // pgx guarantees COMMIT was not sent to PostgreSQL.
	}
	var serverError *pgconn.PgError
	if errors.As(err, &serverError) && serverError.SeverityUnlocalized == "ERROR" {
		return err // PostgreSQL rejected COMMIT and sent its result.
	}
	return confirmSourcePoll(ctx, config, attemptID)
}

func confirmSourcePoll(ctx context.Context, config *pgx.ConnConfig, attemptID string) error {
	// A commit may have succeeded after cancellation or a network timeout.
	// Use a short independent deadline and avoid competing for the pool.
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(checkCtx, config.Copy())
	if err != nil {
		return ErrSourcePollOutcomeUnknown
	}
	defer func() { _ = conn.Close(checkCtx) }()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		var found bool
		err := conn.QueryRow(checkCtx, "SELECT EXISTS(SELECT FROM source_poll_receipts WHERE attempt_id = $1)", attemptID).Scan(&found)
		if err != nil {
			return ErrSourcePollOutcomeUnknown
		}
		if found {
			return nil
		}
		select {
		case <-checkCtx.Done():
			return ErrSourcePollOutcomeUnknown
		case <-ticker.C:
		}
	}
}

// ReadSourcePoll loads the last confirmation, including a zero state for a
// configured source that has yet to complete its first successful poll. The
// confirmation of a source which is bound otherwise than pinned is not shown.
func (s *PgvectorStore) ReadSourcePoll(ctx context.Context, repo string) (SourcePollState, error) {
	condition, args := s.boundCondition(repo)
	state, err := scanSourcePoll(s.pool.QueryRow(ctx, `
		SELECT last_success, last_change, documents FROM source_poll_state WHERE repo = $1`+condition, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		return SourcePollState{}, nil
	}
	return state, err
}

func scanSourcePoll(row pgx.Row) (SourcePollState, error) {
	var state SourcePollState
	var change *time.Time
	if err := row.Scan(&state.LastSuccess, &change, &state.Documents); err != nil {
		return SourcePollState{}, err
	}
	if change != nil {
		state.LastChange = change.UTC()
	}
	state.LastSuccess = state.LastSuccess.UTC()
	return state, nil
}

type memorySourcePoll struct {
	fingerprint string
	state       SourcePollState
}

// RecordSourcePoll mirrors the PostgreSQL confirmation semantics in memory.
func (s *MemoryStore) RecordSourcePoll(ctx context.Context, repo, fingerprint string, documents int) (SourcePollState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return SourcePollState{}, err
	}
	previous := s.sourcePolls[repo]
	now := time.Now().UTC()
	if !now.After(previous.state.LastSuccess) {
		now = previous.state.LastSuccess.Add(time.Microsecond)
	}
	current := SourcePollState{LastSuccess: now, LastChange: previous.state.LastChange, Documents: documents}
	if !previous.state.LastSuccess.IsZero() && previous.fingerprint != fingerprint {
		current.LastChange = now
	}
	s.sourcePolls[repo] = memorySourcePoll{fingerprint: fingerprint, state: current}
	return current, nil
}

// ReadSourcePoll returns the last in-process confirmation of a source.
func (s *MemoryStore) ReadSourcePoll(ctx context.Context, repo string) (SourcePollState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return SourcePollState{}, err
	}
	return s.sourcePolls[repo].state, nil
}
