// Package testdb provides isolated PostgreSQL fixtures for integration tests.
package testdb

import (
	"context"
	"crypto/rand"
	"errors"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pgxvec "github.com/pgvector/pgvector-go/pgx"
)

var testName = regexp.MustCompile(`(?i)(^|[-_])test($|[-_])`)

// Require an explicit database name in the URL and confirm what pgx parsed.
// Neither the original DSN nor driver errors belong in test output.
func parseConfig(dsn string) (*pgxpool.Config, error) {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return nil, errors.New("expected a PostgreSQL URL in TEST_DATABASE_URL")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil || cfg.ConnConfig.Database != strings.TrimPrefix(u.Path, "/") || !testName.MatchString(cfg.ConnConfig.Database) {
		return nil, errors.New("TEST_DATABASE_URL must explicitly name a disposable database such as vedasila_test")
	}
	return cfg, nil
}

func verifyDatabase(ctx context.Context, conn *pgx.Conn, expected string) error {
	var actual string
	if err := conn.QueryRow(ctx, "SELECT pg_catalog.current_database()").Scan(&actual); err != nil || actual != expected {
		return errors.New("unexpected PostgreSQL database")
	}
	return nil
}

// NewPool creates a fresh database per test. No application tables or
// extensions in the supplied database are created, reused or dropped.
// The test role needs CREATEDB and permission to install pgvector.
func NewPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping PostgreSQL integration test")
	}
	cfg, err := parseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cfg.ConnConfig.RuntimeParams["search_path"] = "pg_catalog"
	admin, err := pgx.ConnectConfig(ctx, cfg.ConnConfig.Copy())
	if err != nil {
		t.Fatal("cannot connect to the test database")
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	parent := cfg.ConnConfig.Database
	if err := verifyDatabase(ctx, admin, parent); err != nil {
		t.Fatal(err)
	}

	name := "vedasila_test_" + strings.ToLower(rand.Text())
	quoted := pgx.Identifier{name}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+quoted+" TEMPLATE template0"); err != nil {
		t.Fatal("cannot create isolated PostgreSQL database (requires CREATEDB)")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := verifyDatabase(ctx, admin, parent); err != nil {
			t.Errorf("cannot verify test server for cleanup of %s", name)
			return
		}
		if _, err := admin.Exec(ctx, "DROP DATABASE "+quoted); err != nil {
			t.Errorf("cannot remove isolated database %s", name)
		}
	})

	cfg.ConnConfig.Database = name
	cfg.ConnConfig.RuntimeParams["search_path"] = "fixture"
	setup, err := pgx.ConnectConfig(ctx, cfg.ConnConfig.Copy())
	if err != nil {
		t.Fatal("cannot connect to isolated database")
	}
	defer setup.Close(context.Background())
	if err := verifyDatabase(ctx, setup, name); err != nil {
		t.Fatal(err)
	}
	if _, err := setup.Exec(ctx, "CREATE SCHEMA fixture; CREATE EXTENSION vector WITH SCHEMA fixture"); err != nil {
		t.Fatal("cannot initialize pgvector in isolated database")
	}
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if err := verifyDatabase(ctx, conn, name); err != nil {
			return err
		}
		var isolated bool
		if err := conn.QueryRow(ctx, "SELECT pg_catalog.current_schemas(false) = ARRAY['fixture']::name[]").Scan(&isolated); err != nil || !isolated {
			return errors.New("unsafe PostgreSQL test search path")
		}
		if err := pgxvec.RegisterTypes(ctx, conn); err != nil {
			return errors.New("cannot register test vector types")
		}
		_, err := conn.Exec(ctx, "SET hnsw.ef_search = 200; SET hnsw.iterative_scan = relaxed_order")
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal("cannot open isolated PostgreSQL pool")
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(ctx); err != nil {
		t.Fatal("cannot verify isolated PostgreSQL pool")
	}
	return pool
}
