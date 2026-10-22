// Package postgres is the PostgreSQL PaymentRepository; events share the
// payment's transaction through the outbox.
package postgres

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"

	"github.com/drew/microservice/internal/payment/adapter/eventcodec"
	"github.com/drew/microservice/internal/payment/core/domain"
	"github.com/drew/microservice/internal/payment/core/port"
	"github.com/drew/microservice/internal/pkg/outbox"
	"github.com/drew/microservice/internal/pkg/outbox/pgoutbox"
	pg "github.com/drew/microservice/internal/pkg/postgres"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Migrations is the schema this adapter expects; apply with pgoutbox.Migrations.
var Migrations, _ = fs.Sub(migrations, "migrations")

// Repository stores payments; it embeds the outbox store for the relay.
type Repository struct {
	pgoutbox.Store
	db *sql.DB
}

var (
	_ port.PaymentRepository = (*Repository)(nil)
	_ outbox.Store           = (*Repository)(nil)
)

// New uses db, which must already be migrated.
func New(db *sql.DB) *Repository { return &Repository{Store: pgoutbox.Store{DB: db}, db: db} }

func (r *Repository) Insert(ctx context.Context, p domain.Payment, evs ...domain.Event) error {
	return r.inTx(ctx, evs, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO payments (order_id, customer_id, amount_cents, status, provider_ref, failure_reason, version, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, 0, $7, $8)`,
			p.OrderID, p.CustomerID, p.AmountCents, string(p.Status), p.ProviderRef, p.FailureReason, p.CreatedAt, p.UpdatedAt)
		if pg.IsUniqueViolation(err) {
			return fmt.Errorf("%w: payment for order %s exists", domain.ErrConflict, p.OrderID)
		}
		return err
	})
}

func (r *Repository) Update(ctx context.Context, p domain.Payment, evs ...domain.Event) error {
	return r.inTx(ctx, evs, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE payments SET status = $3, provider_ref = $4, failure_reason = $5, updated_at = $6, version = version + 1
			WHERE order_id = $1 AND version = $2`,
			p.OrderID, p.Version, string(p.Status), p.ProviderRef, p.FailureReason, p.UpdatedAt)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return nil
		}
		if _, err := r.FindByOrder(ctx, p.OrderID); err != nil {
			return err // ErrNotFound
		}
		return fmt.Errorf("%w: order %s", domain.ErrConflict, p.OrderID)
	})
}

func (r *Repository) inTx(ctx context.Context, evs []domain.Event, fn func(*sql.Tx) error) error {
	msgs, err := eventcodec.EncodeAll(ctx, evs)
	if err != nil {
		return err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	if err := pgoutbox.Append(ctx, tx, msgs...); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *Repository) FindByOrder(ctx context.Context, orderID string) (domain.Payment, error) {
	p := domain.Payment{OrderID: orderID}
	var status string
	err := r.db.QueryRowContext(ctx, `
		SELECT customer_id, amount_cents, status, provider_ref, failure_reason, version, created_at, updated_at
		FROM payments WHERE order_id = $1`, orderID,
	).Scan(&p.CustomerID, &p.AmountCents, &status, &p.ProviderRef, &p.FailureReason, &p.Version, &p.CreatedAt, &p.UpdatedAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return domain.Payment{}, fmt.Errorf("%w: order %s", domain.ErrNotFound, orderID)
	case err != nil:
		return domain.Payment{}, fmt.Errorf("find payment %s: %w", orderID, err)
	}
	p.Status, p.CreatedAt, p.UpdatedAt = domain.Status(status), p.CreatedAt.UTC(), p.UpdatedAt.UTC()
	return p, nil
}
