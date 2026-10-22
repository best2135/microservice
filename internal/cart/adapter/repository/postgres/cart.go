// Package postgres is the PostgreSQL CartRepository.
package postgres

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/drew/microservice/internal/cart/adapter/eventcodec"
	"github.com/drew/microservice/internal/cart/core/domain"
	"github.com/drew/microservice/internal/cart/core/port"
	"github.com/drew/microservice/internal/pkg/outbox"
	"github.com/drew/microservice/internal/pkg/outbox/pgoutbox"
	pg "github.com/drew/microservice/internal/pkg/postgres"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Migrations is the schema this adapter expects; apply with pgoutbox.Migrations.
var Migrations, _ = fs.Sub(migrations, "migrations")

// Repository stores carts; it embeds the outbox store for the relay.
type Repository struct {
	pgoutbox.Store
	db *sql.DB
}

var (
	_ port.CartRepository = (*Repository)(nil)
	_ outbox.Store        = (*Repository)(nil)
)

// New uses db, which must already be migrated.
func New(db *sql.DB) *Repository { return &Repository{Store: pgoutbox.Store{DB: db}, db: db} }

func (r *Repository) Find(ctx context.Context, customerID string) (domain.Cart, error) {
	c := domain.Cart{CustomerID: customerID}
	err := r.db.QueryRowContext(ctx, `SELECT coupon_code, version, created_at, updated_at FROM carts WHERE customer_id = $1`, customerID).
		Scan(&c.CouponCode, &c.Version, &c.CreatedAt, &c.UpdatedAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return domain.Cart{}, fmt.Errorf("%w: %s", domain.ErrNotFound, customerID)
	case err != nil:
		return domain.Cart{}, fmt.Errorf("find cart %s: %w", customerID, err)
	}
	c.CreatedAt, c.UpdatedAt = c.CreatedAt.UTC(), c.UpdatedAt.UTC()
	rows, err := r.db.QueryContext(ctx, `SELECT product_id, quantity FROM cart_items WHERE customer_id = $1 ORDER BY line_no`, customerID)
	if err != nil {
		return domain.Cart{}, fmt.Errorf("find cart %s items: %w", customerID, err)
	}
	defer rows.Close()
	for rows.Next() {
		var it domain.Item
		if err := rows.Scan(&it.ProductID, &it.Quantity); err != nil {
			return domain.Cart{}, err
		}
		c.Items = append(c.Items, it)
	}
	return c, rows.Err()
}

func (r *Repository) Save(ctx context.Context, c domain.Cart) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if c.Version == 0 {
		_, err = tx.ExecContext(ctx, `INSERT INTO carts (customer_id, coupon_code, version, created_at, updated_at) VALUES ($1, $2, 1, $3, $4)`,
			c.CustomerID, c.CouponCode, c.CreatedAt, c.UpdatedAt)
		if pg.IsUniqueViolation(err) {
			return fmt.Errorf("%w: cart of %s", domain.ErrConflict, c.CustomerID)
		}
	} else {
		var res sql.Result
		res, err = tx.ExecContext(ctx, `UPDATE carts SET coupon_code = $3, updated_at = $4, version = version + 1
			WHERE customer_id = $1 AND version = $2`, c.CustomerID, c.Version, c.CouponCode, c.UpdatedAt)
		if err == nil {
			if n, _ := res.RowsAffected(); n == 0 {
				return fmt.Errorf("%w: cart of %s", domain.ErrConflict, c.CustomerID)
			}
		}
	}
	if err != nil {
		return fmt.Errorf("save cart %s: %w", c.CustomerID, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM cart_items WHERE customer_id = $1`, c.CustomerID); err != nil {
		return err
	}
	for i, it := range c.Items {
		if _, err := tx.ExecContext(ctx, `INSERT INTO cart_items (customer_id, line_no, product_id, quantity) VALUES ($1, $2, $3, $4)`,
			c.CustomerID, i, it.ProductID, it.Quantity); err != nil {
			return fmt.Errorf("save cart %s items: %w", c.CustomerID, err)
		}
	}
	return tx.Commit()
}

func (r *Repository) Delete(ctx context.Context, customerID string, version int) error {
	res, err := r.db.ExecContext(ctx, `DELETE FROM carts WHERE customer_id = $1 AND version = $2`, customerID, version)
	if err != nil {
		return fmt.Errorf("delete cart %s: %w", customerID, err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	if _, err := r.Find(ctx, customerID); err != nil {
		return err
	}
	return fmt.Errorf("%w: cart of %s", domain.ErrConflict, customerID)
}

// ExpireIdle claims idle carts with FOR UPDATE SKIP LOCKED, so several
// replicas can run the expiry job at once without double-counting a cart.
func (r *Repository) ExpireIdle(ctx context.Context, cutoff time.Time, limit int, event func(domain.Cart) domain.Event) (int, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `
		SELECT c.customer_id, c.coupon_code, c.version, c.created_at, c.updated_at,
		       (SELECT count(*) FROM cart_items i WHERE i.customer_id = c.customer_id)
		FROM carts c WHERE c.updated_at < $1 ORDER BY c.updated_at LIMIT $2
		FOR UPDATE SKIP LOCKED`, cutoff, limit)
	if err != nil {
		return 0, fmt.Errorf("expire carts: %w", err)
	}
	var idle []domain.Cart
	for rows.Next() {
		var (
			c     domain.Cart
			items int
		)
		if err := rows.Scan(&c.CustomerID, &c.CouponCode, &c.Version, &c.CreatedAt, &c.UpdatedAt, &items); err != nil {
			rows.Close()
			return 0, err
		}
		c.Items = make([]domain.Item, items) // only the count matters to the event
		c.UpdatedAt = c.UpdatedAt.UTC()
		idle = append(idle, c)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, c := range idle {
		m, err := eventcodec.Encode(ctx, event(c))
		if err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM carts WHERE customer_id = $1`, c.CustomerID); err != nil {
			return 0, err
		}
		if err := pgoutbox.Append(ctx, tx, m); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(idle), nil
}
