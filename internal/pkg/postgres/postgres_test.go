package postgres_test

import (
	"context"
	"errors"
	"testing"
	"testing/fstest"

	"github.com/drew/microservice/internal/pkg/postgres"
	"github.com/drew/microservice/internal/pkg/postgres/pgtest"
)

func TestMigrate(t *testing.T) {
	ctx := context.Background()
	db := pgtest.DB(t)

	v1 := fstest.MapFS{
		"002_add_column.sql": {Data: []byte(`ALTER TABLE t ADD COLUMN name text`)},
		"001_create.sql":     {Data: []byte(`CREATE TABLE t (id int PRIMARY KEY)`)},
	}
	if err := postgres.Migrate(ctx, db, v1); err != nil {
		t.Fatalf("Migrate (files must run in name order): %v", err)
	}

	// A failing migration rolls back entirely and is not recorded...
	v2 := fstest.MapFS{
		"001_create.sql":     v1["001_create.sql"],
		"002_add_column.sql": v1["002_add_column.sql"],
		"003_broken.sql":     {Data: []byte(`CREATE TABLE u (id int); SELECT no_such_function()`)},
	}
	if err := postgres.Migrate(ctx, db, v2); err == nil {
		t.Fatal("broken migration succeeded")
	}
	var tables int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pg_tables WHERE tablename = 'u' AND schemaname = current_schema()`).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("partial migration left table u behind (count %d, err %v)", tables, err)
	}

	// ...so fixing it and starting again applies it, without re-running 001/002.
	v2["003_broken.sql"] = &fstest.MapFile{Data: []byte(`CREATE TABLE u (id int)`)}
	if err := postgres.Migrate(ctx, db, v2); err != nil {
		t.Fatalf("Migrate after fix: %v", err)
	}
	var applied int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&applied); err != nil || applied != 3 {
		t.Fatalf("schema_migrations rows = %d (err %v), want 3", applied, err)
	}
}

func TestIsUniqueViolation(t *testing.T) {
	ctx := context.Background()
	db := pgtest.DB(t)
	if _, err := db.ExecContext(ctx, `CREATE TABLE t (id int PRIMARY KEY); INSERT INTO t VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	_, err := db.ExecContext(ctx, `INSERT INTO t VALUES (1)`)
	if !postgres.IsUniqueViolation(err) {
		t.Fatalf("IsUniqueViolation(%v) = false", err)
	}
	if postgres.IsUniqueViolation(errors.New("other")) || postgres.IsUniqueViolation(nil) {
		t.Fatal("non-database errors reported as unique violations")
	}
}

func TestChecker(t *testing.T) {
	db := pgtest.DB(t)
	c := postgres.Checker{DB: db}
	if err := c.Check(context.Background()); err != nil {
		t.Fatalf("healthy database: %v", err)
	}
	_ = db.Close()
	if err := c.Check(context.Background()); err == nil {
		t.Fatal("closed pool reported healthy")
	}
}
