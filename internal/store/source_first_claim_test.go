package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A source without a binding has no row to lock. A first claim which stalls
// after its cleanup must still keep every other change of the binding waiting,
// or it would later take over what another instance has published meanwhile.
func TestPgFirstClaimIsSerialized(t *testing.T) {
	beta, gamma := clientBinding("beta", "clients/beta"), clientBinding("gamma", "clients/gamma")
	gamma.Branch = "next" // other data, also for a pass without Workspaces
	for name, test := range map[string]struct {
		second func(ctx context.Context, s *PgvectorStore) error
		want   error
		bound  int // bindings of beta afterwards
	}{
		"claim": {func(ctx context.Context, s *PgvectorStore) error {
			_, err := s.ClaimSource(ctx, gamma, false, time.Hour)
			return err
		}, ErrSourceRebound, 1},
		"confirm": {func(ctx context.Context, s *PgvectorStore) error { return s.ConfirmSource(ctx, gamma) }, nil, 1},
		"forget":  {func(ctx context.Context, s *PgvectorStore) error { return s.ForgetSource(ctx, gamma) }, nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			s, parent := newSchemaTestStore(t)
			ctx, stop := context.WithTimeout(parent, 10*time.Second)
			defer stop()

			// The first claim stops at the poll state, right before it writes.
			blocker, err := s.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = blocker.Rollback(context.Background()) }()
			if _, err := blocker.Exec(ctx, "LOCK TABLE source_poll_state IN SHARE MODE"); err != nil {
				t.Fatal(err)
			}
			first, second := make(chan error, 1), make(chan error, 1)
			waitForWaiters := func(want int) {
				t.Helper()
				for {
					var waiting int
					if err := blocker.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE NOT granted
						AND (relation = 'source_poll_state'::regclass OR locktype = 'advisory' AND objsubid = 1)
						AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&waiting); err != nil {
						t.Fatalf("count waiting transactions: %v", err)
					}
					if waiting == want {
						return
					}
					select {
					case err := <-first:
						t.Fatalf("the first claim did not wait: %v", err)
					case err := <-second:
						t.Fatalf("the second change did not wait: %v", err)
					case <-time.After(10 * time.Millisecond):
					}
				}
			}
			go func() {
				_, err := s.ClaimSource(ctx, beta, false, time.Hour)
				first <- err
			}()
			waitForWaiters(1)
			go func() { second <- test.second(ctx, s) }()
			waitForWaiters(2)
			if err := blocker.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-first; err != nil {
				t.Errorf("first claim: %v", err)
			}
			if err := <-second; !errors.Is(err, test.want) {
				t.Errorf("second change: %v, want %v", err, test.want)
			}
			if n := countRows(t, s, "source_bindings WHERE workspace = 'beta'"); n != test.bound {
				t.Errorf("%d bindings of the first claim, want %d", n, test.bound)
			}
		})
	}
}
