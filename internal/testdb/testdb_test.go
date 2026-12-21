package testdb

import (
	"strings"
	"testing"
)

func TestRequireTestDatabase(t *testing.T) {
	for _, dsn := range []string{
		"postgres://user:canary@test.example.org/manual",
		"postgres://user:canary-test@localhost/manual",
		"postgres://test:canary@localhost/manual",
		"postgres://user:canary@localhost/manual?application_name=test",
		"postgres://user:canary@localhost/latest",
		"postgres://user:canary@localhost/demo_test?dbname=manual",
		"postgres://user:canary@localhost/%zz",
	} {
		_, err := parseConfig(dsn)
		if err == nil || strings.Contains(err.Error(), "canary") {
			t.Fatal("expected a rejection without credentials")
		}
	}
	for _, name := range []string{"test", "mcp_kb_test", "test-manual", "demo_TEST_db"} {
		if _, err := parseConfig("postgres://user@localhost/" + name); err != nil {
			t.Errorf("valid test name %s: %v", name, err)
		}
	}
}

func TestIsolatedDatabase(t *testing.T) {
	pool := NewPool(t)
	var db, schema string
	if err := pool.QueryRow(t.Context(), "SELECT current_database(), current_schema()").Scan(&db, &schema); err != nil ||
		!strings.HasPrefix(db, "vedasila_test_") || schema != "fixture" {
		t.Fatal("expected an isolated database and schema")
	}
	conn, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatal("cannot acquire fixture connection")
	}
	err = verifyDatabase(t.Context(), conn.Conn(), db+"_other")
	conn.Release()
	if err == nil {
		t.Fatal("accepted a connection to an unexpected database")
	}
	if _, err := pool.Exec(t.Context(), "CREATE TABLE public.sentinel(id int)"); err != nil {
		t.Fatal(err)
	}
	var hidden bool
	if err := pool.QueryRow(t.Context(), "SELECT to_regclass('sentinel') IS NULL").Scan(&hidden); err != nil || !hidden {
		t.Fatal("fixture resolves a table in public")
	}
}
