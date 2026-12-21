package store

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPgSourcePollRecorderLosesLockSession(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	repo := t.Name()
	release, oldRecorder, acquired, err := s.TryLockSourcePoll(ctx, repo)
	if err != nil || !acquired {
		t.Fatalf("acquire first lock: acquired=%v err=%v", acquired, err)
	}
	defer release()
	if _, err := oldRecorder(ctx, "initial snapshot", 1); err != nil {
		t.Fatal(err)
	}

	// Terminate precisely the connection holding this test's two-key repo
	// lock. The indexer has finished the source work and still holds its
	// recorder when the connection is lost.
	var pid int32
	err = s.pool.QueryRow(ctx, `
		SELECT pid FROM pg_catalog.pg_locks
		WHERE locktype = 'advisory' AND granted AND objsubid = 2
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		AND classid = $1::int4::oid AND objid = hashtext('index:' || $2)::oid`, advisoryLockNamespace, repo).Scan(&pid)
	if err != nil {
		t.Fatalf("resolve repo lock backend: %v", err)
	}
	var stopped bool
	if err := s.pool.QueryRow(ctx, "SELECT pg_terminate_backend($1, 5000)", pid).Scan(&stopped); err != nil || !stopped {
		t.Fatalf("terminate the test lock session: stopped=%v err=%v", stopped, err)
	}

	other := NewPgvectorStore(s.pool)
	done, recorder, acquired, err := other.TryLockSourcePoll(ctx, repo)
	if err != nil || !acquired {
		t.Fatalf("acquire replacement lock: acquired=%v err=%v", acquired, err)
	}
	defer done()
	latest, err := recorder(ctx, "new snapshot", 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := oldRecorder(ctx, "stale snapshot", 3); err == nil {
		t.Fatal("recorder on the terminated session accepted a stale snapshot")
	}
	state, err := s.ReadSourcePoll(ctx, repo)
	if err != nil || state.Documents != 2 || state != latest {
		t.Fatalf("terminated holder overwrote the replacement confirmation: %+v, %v", state, err)
	}
	done()
	if _, err := recorder(ctx, "after release", 4); !errors.Is(err, errSourcePollReleased) {
		t.Fatalf("released recorder was still usable: %v", err)
	}
}

type commitReplyLoss struct {
	pgx.Tx
	commit func(context.Context) error
}

func (tx commitReplyLoss) Commit(ctx context.Context) error { return tx.commit(ctx) }

type sourcePollTrace struct {
	start func(context.Context, string) context.Context
	end   func(pgx.TraceQueryEndData)
}

func (trace sourcePollTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return trace.start(ctx, data.SQL)
}

func (trace sourcePollTrace) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if trace.end != nil {
		trace.end(data)
	}
}

func TestPgSourcePollCommitNotSent(t *testing.T) {
	for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(want.Error(), func(t *testing.T) {
			s, ctx := newSchemaTestStore(t)
			var receiptReads int
			s = sourcePollStoreWithTrace(t, s, sourcePollTrace{start: func(ctx context.Context, sql string) context.Context {
				if strings.Contains(sql, "SELECT EXISTS(SELECT FROM source_poll_receipts") {
					receiptReads++
				}
				if sql != "commit" {
					return ctx
				}
				// The app has already passed its context check. pgx gets a
				// canceled/deadline context immediately before sending COMMIT.
				if want == context.DeadlineExceeded {
					expired, cancel := context.WithDeadline(ctx, time.Unix(1, 0))
					cancel()
					return expired
				}
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				return canceled
			}})
			release, record, acquired, err := s.TryLockSourcePoll(ctx, t.Name())
			if err != nil || !acquired {
				t.Fatalf("acquire repo lock: acquired=%v err=%v", acquired, err)
			}
			defer release()
			if _, err := record(ctx, "snapshot", 1); !errors.Is(err, want) || !pgconn.SafeToRetry(err) || receiptReads != 0 {
				t.Fatalf("expected an unsent COMMIT with no receipt reads, got %v and %d reads", err, receiptReads)
			}
			if state, err := s.ReadSourcePoll(ctx, t.Name()); err != nil || !state.LastSuccess.IsZero() || countRows(t, s, "source_poll_receipts") != 0 {
				t.Fatalf("unsent commit published a source snapshot: %+v, %v", state, err)
			}
		})
	}
}

func sourcePollStoreWithTrace(t *testing.T, st *PgvectorStore, trace pgx.QueryTracer) *PgvectorStore {
	t.Helper()
	config := st.pool.Config()
	config.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return NewPgvectorStore(pool)
}

func TestPgSourceHeadingNoOpCommit(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	var deletions int
	s = sourcePollStoreWithTrace(t, s, sourcePollTrace{
		start: func(ctx context.Context, sql string) context.Context {
			if sql == "commit" {
				expired, cancel := context.WithDeadline(ctx, time.Unix(1, 0))
				cancel()
				return expired
			}
			return ctx
		},
		end: func(data pgx.TraceQueryEndData) {
			if data.CommandTag.Delete() && data.CommandTag.RowsAffected() == 0 {
				deletions++
			}
		},
	})
	var commit *commitError
	if _, err := s.HeadingVersions(ctx, t.Name(), 1, []string{}); !errors.As(err, &commit) ||
		!errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrHeadingPublication) || deletions != 2 {
		t.Fatalf("empty cleanup should return only a transaction error, got %v after %d empty deletes", err, deletions)
	}
}

func TestPgSourcePollLostCommitReply(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	repo := t.Name()
	conn, release, acquired, err := s.tryLockRepo(ctx, repo)
	if err != nil || !acquired {
		t.Fatalf("acquire first lock: acquired=%v err=%v", acquired, err)
	}
	defer release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const lost = "committed-before-reply-was-lost"
	state, err := writeSourcePoll(ctx, tx, lost, repo, "old snapshot", 1)
	if err != nil {
		t.Fatal(err)
	}
	// Every pooled connection is occupied while recovery must connect and
	// find the exact receipt, even after another holder advances the corpus.
	var pooled []*pgxpool.Conn
	defer func() {
		for _, c := range pooled {
			c.Release()
		}
	}()
	acquireCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for range s.pool.Config().MaxConns {
		c, err := s.pool.Acquire(acquireCtx)
		if err != nil {
			t.Fatal(err)
		}
		pooled = append(pooled, c)
	}
	var newer SourcePollState
	lostReply := commitReplyLoss{tx, func(ctx context.Context) error {
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		release() // The old session and advisory lock are gone.
		done, record, acquired, err := s.TryLockSourcePoll(ctx, repo)
		if err != nil || !acquired {
			t.Fatalf("acquire replacement lock: acquired=%v err=%v", acquired, err)
		}
		defer done()
		newer, err = record(ctx, "newer snapshot", 2)
		if err != nil {
			t.Fatal(err)
		}
		return io.ErrUnexpectedEOF
	}}
	if err := commitSourcePoll(ctx, lostReply, conn.Config(), lost); err != nil || !newer.LastSuccess.After(state.LastSuccess) {
		t.Fatalf("could not confirm the older commit while the pool was full: %v", err)
	}
	for _, c := range pooled {
		c.Release()
	}
	pooled = nil
	if current, err := s.ReadSourcePoll(ctx, repo); err != nil || current != newer || current.Documents != 2 {
		t.Fatalf("confirmation disturbed the current record: %+v, %v", current, err)
	}
}

func TestPgSourcePollReceiptVisibility(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	conn, release, acquired, err := s.tryLockRepo(ctx, t.Name())
	if err != nil || !acquired {
		t.Fatalf("acquire repo lock: acquired=%v err=%v", acquired, err)
	}
	defer release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const receipt = "held-until-first-read"
	if _, err := writeSourcePoll(ctx, tx, receipt, t.Name(), "snapshot", 1); err != nil {
		t.Fatal(err)
	}
	firstRead := make(chan struct{})
	var once sync.Once
	var receiptReads int
	config := conn.Config()
	config.Tracer = sourcePollTrace{
		start: func(ctx context.Context, sql string) context.Context {
			if strings.Contains(sql, "SELECT EXISTS(SELECT FROM source_poll_receipts") {
				receiptReads++
			}
			return ctx
		},
		end: func(data pgx.TraceQueryEndData) {
			if receiptReads > 0 && data.Err == nil {
				once.Do(func() { close(firstRead) })
			}
		},
	}
	committed := make(chan error, 1)
	lostReply := commitReplyLoss{tx, func(ctx context.Context) error {
		go func() {
			select {
			case <-firstRead:
				committed <- tx.Commit(ctx)
			case <-ctx.Done():
				committed <- ctx.Err()
			}
		}()
		return io.ErrUnexpectedEOF
	}}
	err = commitSourcePoll(ctx, lostReply, config, receipt)
	if txErr := <-committed; txErr != nil || err != nil || receiptReads < 2 {
		t.Fatalf("delayed receipt did not reconcile after the first read: commit %v, lookup %v, reads %d", txErr, err, receiptReads)
	}
}

func TestPgSourcePollForeignReceiptDoesNotConfirm(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	repo := t.Name()
	conn, release, acquired, err := s.tryLockRepo(ctx, repo)
	if err != nil || !acquired {
		t.Fatalf("acquire repo lock: acquired=%v err=%v", acquired, err)
	}
	defer release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const missing = "rolled-back-before-reply"
	if _, err := writeSourcePoll(ctx, tx, missing, repo, "old snapshot", 1); err != nil {
		t.Fatal(err)
	}
	var lookupStarted time.Time
	lostReply := commitReplyLoss{tx, func(ctx context.Context) error {
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		release()
		done, record, acquired, err := s.TryLockSourcePoll(ctx, repo)
		if err != nil || !acquired {
			t.Fatalf("acquire replacement lock: acquired=%v err=%v", acquired, err)
		}
		_, recordErr := record(ctx, "competing snapshot", 2)
		done()
		if recordErr != nil {
			t.Fatal(recordErr)
		}
		lookupStarted = time.Now()
		return io.ErrUnexpectedEOF
	}}
	err = commitSourcePoll(ctx, lostReply, conn.Config(), missing)
	if lookupStarted.IsZero() {
		t.Fatal("commit reply was not lost in the test")
	}
	elapsed := time.Since(lookupStarted)
	if elapsed > 6*time.Second {
		t.Fatalf("confirmation exceeded the lookup budget: %s", elapsed)
	}
	t.Logf("confirmation lookup took %s", elapsed)
	if !errors.Is(err, ErrSourcePollOutcomeUnknown) {
		t.Fatalf("a different receipt resolved a lost response: %v", err)
	}
	if state, err := s.ReadSourcePoll(ctx, repo); err != nil || state.Documents != 2 || countRows(t, s, "source_poll_receipts") != 1 {
		t.Fatalf("expected only the second poll to be committed: %+v, %v", state, err)
	}
}

func TestPgSourcePollReceiptGC(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	if _, err := s.pool.Exec(ctx, `INSERT INTO source_poll_receipts (attempt_id, confirmed_at)
		SELECT 'old-' || id, statement_timestamp() - INTERVAL '1 hour' FROM generate_series(1, 300) id`); err != nil {
		t.Fatal(err)
	}
	release, record, acquired, err := s.TryLockSourcePoll(ctx, t.Name())
	if err != nil || !acquired {
		t.Fatalf("acquire repo lock: acquired=%v err=%v", acquired, err)
	}
	defer release()
	for _, rows := range []int{45, 2} { // remaining expired rows plus fresh receipts
		if _, err := record(ctx, "snapshot", 0); err != nil {
			t.Fatal(err)
		}
		if got := countRows(t, s, "source_poll_receipts"); got != rows {
			t.Fatalf("receipt count = %d, want %d", got, rows)
		}
	}
}
