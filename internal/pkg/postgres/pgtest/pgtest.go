// Package pgtest gives integration tests a private, throwaway Postgres schema.
//
// Tests run only when TEST_DATABASE_URL is set (make test-integration does
// that); otherwise they are skipped, so `go test ./...` never needs Docker.
package pgtest

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/drew/microservice/internal/pkg/id"
	"github.com/drew/microservice/internal/pkg/postgres"
)

// EnvVar names the variable holding the test database URL.
const EnvVar = "TEST_DATABASE_URL"

// DB returns a pool whose search_path is a fresh schema, dropped when the test
// ends. Tests sharing one database therefore never see each other's rows.
func DB(t testing.TB) *sql.DB {
	t.Helper()
	db, err := postgres.Open(context.Background(), URL(t), postgres.Telemetry{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() }) // runs before DROP SCHEMA (LIFO)
	return db
}

// URL creates a fresh schema, dropped when the test ends, and returns a
// connection URL that selects it. Open it yourself to pass custom telemetry or
// to reconnect to the same data, e.g. to simulate a restart.
func URL(t testing.TB) string {
	t.Helper()
	base := os.Getenv(EnvVar)
	if base == "" {
		t.Skipf("%s not set; run `make test-integration`", EnvVar)
	}
	ctx := context.Background()

	admin, err := postgres.Open(ctx, base, postgres.Telemetry{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	schema := "test_" + strings.ReplaceAll(id.NewUUID(), "-", "")
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE") })

	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("%s must be a postgres:// URL: %v", EnvVar, err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}
