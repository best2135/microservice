// Package postgres opens instrumented database/sql pools on the pgx driver,
// applies embedded SQL migrations and reports database health. Repository
// adapters build on it; the core never imports it.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"time"

	"github.com/XSAM/otelsql"
	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

// Telemetry carries the providers used for query spans and pool metrics. Nil
// providers fall back to the OpenTelemetry globals.
type Telemetry struct {
	TracerProvider trace.TracerProvider
	MeterProvider  metric.MeterProvider
}

// ConnectTimeout bounds how long Open waits for the database to accept
// connections, which covers a container that is still starting.
const ConnectTimeout = 15 * time.Second

// Open returns a connection pool for url (a postgres:// URL or key=value DSN)
// once the database answers a ping. Every query gets a client span and feeds
// db.client.operation.duration; pool usage is exported as db.sql.connection.*.
func Open(ctx context.Context, url string, tel Telemetry) (*sql.DB, error) {
	opts := []otelsql.Option{
		otelsql.WithAttributes(append(otelsql.AttributesFromDSN(url), semconv.DBSystemNamePostgreSQL)...),
		otelsql.WithSpanOptions(otelsql.SpanOptions{
			OmitConnResetSession: true,
			OmitConnPrepare:      true,
			OmitRows:             true,
		}),
	}
	if tel.TracerProvider != nil {
		opts = append(opts, otelsql.WithTracerProvider(tel.TracerProvider))
	}
	if tel.MeterProvider != nil {
		opts = append(opts, otelsql.WithMeterProvider(tel.MeterProvider))
	}

	db, err := otelsql.Open("pgx", url, opts...)
	if err != nil {
		return nil, fmt.Errorf("postgres: open: %w", err)
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(10)
	db.SetConnMaxIdleTime(5 * time.Minute)
	if _, err := otelsql.RegisterDBStatsMetrics(db, opts...); err != nil {
		return nil, errors.Join(fmt.Errorf("postgres: pool metrics: %w", err), db.Close())
	}

	if err := waitReady(ctx, db); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return db, nil
}

func waitReady(ctx context.Context, db *sql.DB) error {
	ctx, cancel := context.WithTimeout(ctx, ConnectTimeout)
	defer cancel()
	for {
		err := db.PingContext(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("postgres: not reachable after %s: %w", ConnectTimeout, err)
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// migrationLockID is an arbitrary key for pg_advisory_lock, so replicas that
// start together apply migrations one at a time.
const migrationLockID = 7_340_001

// Migrate applies every *.sql file in the given sets that has not been
// applied yet: set by set, each in lexical order (name them 001_x.sql,
// 002_y.sql, ...). File names are the version keys, so they must be unique
// across sets. Each file runs in its own transaction together with its row
// in schema_migrations, so a failed migration leaves no trace and is retried
// on the next start.
func Migrate(ctx context.Context, db *sql.DB, sets ...fs.FS) error {
	type file struct {
		fsys fs.FS
		name string
	}
	var files []file
	for _, fsys := range sets {
		names, err := fs.Glob(fsys, "*.sql")
		if err != nil {
			return fmt.Errorf("postgres: list migrations: %w", err)
		}
		slices.Sort(names)
		for _, n := range names {
			files = append(files, file{fsys, n})
		}
	}

	// Advisory locks belong to a session, so pin one connection.
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("postgres: migrate: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, migrationLockID); err != nil {
		return fmt.Errorf("postgres: migration lock: %w", err)
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, migrationLockID) // also released when the session ends

	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    text PRIMARY KEY,
		applied_at timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		return fmt.Errorf("postgres: create schema_migrations: %w", err)
	}

	for _, f := range files {
		version := path.Base(f.name)
		var applied bool
		if err := conn.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, version).Scan(&applied); err != nil {
			return fmt.Errorf("postgres: migration %s: %w", version, err)
		}
		if applied {
			continue
		}
		script, err := fs.ReadFile(f.fsys, f.name)
		if err != nil {
			return fmt.Errorf("postgres: migration %s: %w", version, err)
		}
		if err := applyMigration(ctx, conn, version, string(script)); err != nil {
			return fmt.Errorf("postgres: migration %s: %w", version, err)
		}
	}
	return nil
}

func applyMigration(ctx context.Context, conn *sql.Conn, version, script string) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // no-op after Commit
	if _, err := tx.ExecContext(ctx, script); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, version); err != nil {
		return err
	}
	return tx.Commit()
}

// Checker reports database reachability for /readyz (httpx.Checker).
type Checker struct{ DB *sql.DB }

func (Checker) Name() string                      { return "postgres" }
func (c Checker) Check(ctx context.Context) error { return c.DB.PingContext(ctx) }

// IsUniqueViolation reports whether err is a unique or primary key conflict.
func IsUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
