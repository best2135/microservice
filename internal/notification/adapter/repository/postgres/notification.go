// Package postgres is the PostgreSQL NotificationRepository.
package postgres

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"

	"github.com/drew/microservice/internal/notification/core/domain"
	"github.com/drew/microservice/internal/notification/core/port"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Migrations is the schema this adapter expects; pass it to postgres.Migrate.
var Migrations, _ = fs.Sub(migrations, "migrations")

// Repository stores notifications in the notifications table.
type Repository struct{ db *sql.DB }

var _ port.NotificationRepository = (*Repository)(nil)

// New uses db, which must already be migrated.
func New(db *sql.DB) *Repository { return &Repository{db: db} }

func (r *Repository) Exists(ctx context.Context, id string) (bool, error) {
	var ok bool
	if err := r.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM notifications WHERE id = $1)`, id).Scan(&ok); err != nil {
		return false, fmt.Errorf("notification exists %s: %w", id, err)
	}
	return ok, nil
}

func (r *Repository) Save(ctx context.Context, n domain.Notification) error {
	if _, err := r.db.ExecContext(ctx, `
		INSERT INTO notifications (id, audience, customer_id, email, order_id, kind, message, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (id) DO NOTHING`,
		n.ID, string(n.Audience), n.CustomerID, n.Email, n.OrderID, string(n.Kind), n.Message, n.CreatedAt,
	); err != nil {
		return fmt.Errorf("save notification %s: %w", n.ID, err)
	}
	return nil
}

// ListByCustomer orders by time, then ID in byte order (COLLATE "C"), to
// match the in-memory adapter whatever the database locale.
func (r *Repository) ListByCustomer(ctx context.Context, customerID string, limit int) ([]domain.Notification, error) {
	return r.list(ctx, `WHERE audience = 'customer' AND customer_id = $1`, customerID, limit)
}

func (r *Repository) ListByAudience(ctx context.Context, audience domain.Audience, limit int) ([]domain.Notification, error) {
	return r.list(ctx, `WHERE audience = $1`, string(audience), limit)
}

func (r *Repository) list(ctx context.Context, where, arg string, limit int) ([]domain.Notification, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, audience, customer_id, email, order_id, kind, message, created_at FROM notifications
		`+where+` ORDER BY created_at DESC, id COLLATE "C" DESC LIMIT $2`, arg, limit)
	if err != nil {
		return nil, fmt.Errorf("list notifications: %w", err)
	}
	defer rows.Close()
	out := []domain.Notification{}
	for rows.Next() {
		var (
			n              domain.Notification
			audience, kind string
		)
		if err := rows.Scan(&n.ID, &audience, &n.CustomerID, &n.Email, &n.OrderID, &kind, &n.Message, &n.CreatedAt); err != nil {
			return nil, fmt.Errorf("list notifications: %w", err)
		}
		n.Audience, n.Kind, n.CreatedAt = domain.Audience(audience), domain.Kind(kind), n.CreatedAt.UTC()
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list notifications: %w", err)
	}
	return out, nil
}
