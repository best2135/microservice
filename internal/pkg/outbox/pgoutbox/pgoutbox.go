// Package pgoutbox is the Postgres outbox table, shared by every service that
// publishes events. A repository calls Append inside its own transaction, so
// the business change and its events commit together; Store drains the table
// for the relay.
package pgoutbox

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"

	"github.com/drew/microservice/internal/pkg/outbox"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Migrations creates the outbox table; apply it with postgres.Migrate next to
// the service's own migrations.
var Migrations, _ = fs.Sub(migrations, "migrations")

// Append records msgs in tx. A message whose ID is already recorded is
// skipped, so re-recording an event is harmless.
func Append(ctx context.Context, tx *sql.Tx, msgs ...outbox.Message) error {
	for _, m := range msgs {
		headers, err := json.Marshal(m.Headers)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO outbox (id, subject, payload, headers, created_at)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (id) DO NOTHING`,
			m.ID, m.Subject, m.Payload, headers, m.CreatedAt,
		); err != nil {
			return fmt.Errorf("outbox: append %s: %w", m.ID, err)
		}
	}
	return nil
}

// Store implements outbox.Store over the outbox table.
type Store struct{ DB *sql.DB }

var _ outbox.Store = Store{}

// PublishPending implements outbox.Store. FOR UPDATE SKIP LOCKED lets several
// replicas run relays without publishing the same row twice; each takes a
// different batch. (Across replicas, events are then only roughly ordered.)
func (s Store) PublishPending(ctx context.Context, limit int, publish func(context.Context, outbox.Message) error) (int, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("outbox: %w", err)
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `
		SELECT id, subject, payload, headers, created_at FROM outbox
		WHERE published_at IS NULL ORDER BY seq LIMIT $1
		FOR UPDATE SKIP LOCKED`, limit)
	if err != nil {
		return 0, fmt.Errorf("outbox: %w", err)
	}
	var batch []outbox.Message
	for rows.Next() {
		var (
			m       outbox.Message
			headers []byte
		)
		if err := rows.Scan(&m.ID, &m.Subject, &m.Payload, &headers, &m.CreatedAt); err != nil {
			rows.Close()
			return 0, fmt.Errorf("outbox: %w", err)
		}
		if err := json.Unmarshal(headers, &m.Headers); err != nil {
			rows.Close()
			return 0, fmt.Errorf("outbox: message %s headers: %w", m.ID, err)
		}
		batch = append(batch, m)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("outbox: %w", err)
	}
	if len(batch) == 0 {
		return 0, nil
	}

	var published []string
	var pubErr error
	for _, m := range batch {
		if pubErr = publish(ctx, m); pubErr != nil {
			break
		}
		published = append(published, m.ID)
	}
	if len(published) > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE outbox SET published_at = now() WHERE id = ANY($1)`, published); err != nil {
			return 0, errors.Join(fmt.Errorf("outbox: mark published: %w", err), pubErr)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM outbox WHERE published_at < now() - interval '7 days'`); err != nil {
			return 0, errors.Join(fmt.Errorf("outbox: prune: %w", err), pubErr)
		}
	}
	if err := tx.Commit(); err != nil {
		// The broker has them but we couldn't record it: they'll be published
		// again, and JetStream's duplicate window drops the repeats.
		return 0, errors.Join(fmt.Errorf("outbox: commit: %w", err), pubErr)
	}
	return len(published), pubErr
}
