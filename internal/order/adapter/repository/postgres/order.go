// Package postgres is the PostgreSQL order repository: orders, coupons and
// the outbox, which share transactions. It satisfies the same ports as the
// in-memory adapter and passes the same contract tests (repotest).
package postgres

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"

	"github.com/drew/microservice/internal/order/adapter/eventcodec"
	"github.com/drew/microservice/internal/order/core/domain"
	"github.com/drew/microservice/internal/order/core/port"
	"github.com/drew/microservice/internal/pkg/outbox"
	"github.com/drew/microservice/internal/pkg/outbox/pgoutbox"
	pg "github.com/drew/microservice/internal/pkg/postgres"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Migrations is the schema this adapter expects; pass it to postgres.Migrate
// together with pgoutbox.Migrations.
var Migrations, _ = fs.Sub(migrations, "migrations")

// OrderRepository stores an order as one orders row plus its order_items, and
// its events in the shared outbox table (whose Store it embeds).
type OrderRepository struct {
	pgoutbox.Store
	db *sql.DB
}

var (
	_ port.OrderRepository  = (*OrderRepository)(nil)
	_ port.CouponRepository = (*OrderRepository)(nil)
	_ outbox.Store          = (*OrderRepository)(nil)
)

// NewOrderRepository uses db, which must already be migrated.
func NewOrderRepository(db *sql.DB) *OrderRepository {
	return &OrderRepository{Store: pgoutbox.Store{DB: db}, db: db}
}

func (r *OrderRepository) Create(ctx context.Context, o domain.Order, evs ...domain.Event) error {
	return r.inTx(ctx, func(tx *sql.Tx) error {
		if code := o.Discount.CouponCode; code != "" {
			if err := redeem(ctx, tx, code); err != nil {
				return err
			}
		}
		a := o.ShippingAddress
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO orders (id, customer_id, status, failure_reason, version, coupon_code, discount_cents,
			                    created_at, updated_at,
			                    ship_name, ship_line1, ship_line2, ship_city, ship_postal_code, ship_country)
			VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
			o.ID, o.CustomerID, string(o.Status), o.FailureReason, o.Version, o.Discount.CouponCode, o.Discount.Cents,
			o.CreatedAt, o.UpdatedAt, a.Name, a.Line1, a.Line2, a.City, a.PostalCode, a.Country,
		); pg.IsUniqueViolation(err) {
			return fmt.Errorf("%w: %s", domain.ErrOrderExists, o.ID)
		} else if err != nil {
			return fmt.Errorf("insert order %s: %w", o.ID, err)
		}
		for i, it := range o.Items {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO order_items (order_id, line_no, product_id, name, quantity, unit_price_cents)
				VALUES ($1, $2, $3, $4, $5, $6)`,
				o.ID, i, it.ProductID, it.Name, it.Quantity, it.UnitPriceCents,
			); err != nil {
				return fmt.Errorf("insert order %s items: %w", o.ID, err)
			}
		}
		return appendEvents(ctx, tx, evs)
	})
}

// redeem takes one use of a coupon. The WHERE clause does the limit check
// and the increment in one statement, so concurrent orders can't overshoot.
func redeem(ctx context.Context, tx *sql.Tx, code string) error {
	res, err := tx.ExecContext(ctx, `
		UPDATE coupons SET redemptions = redemptions + 1
		WHERE code = $1 AND redemptions < max_redemptions`, code)
	if err != nil {
		return fmt.Errorf("redeem coupon %s: %w", code, err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM coupons WHERE code = $1)`, code).Scan(&exists); err != nil {
		return fmt.Errorf("redeem coupon %s: %w", code, err)
	}
	if !exists {
		return fmt.Errorf("%w: unknown code %s", domain.ErrCouponInvalid, code)
	}
	return fmt.Errorf("%w: %s", domain.ErrCouponExhausted, code)
}

// Update writes the fields that change after creation. Items, address and
// discount are fixed when the order is placed.
func (r *OrderRepository) Update(ctx context.Context, o domain.Order, releaseCoupon bool, evs ...domain.Event) error {
	return r.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE orders SET status = $3, failure_reason = $4, updated_at = $5, version = version + 1
			WHERE id = $1 AND version = $2`,
			o.ID, o.Version, string(o.Status), o.FailureReason, o.UpdatedAt)
		if err != nil {
			return fmt.Errorf("update order %s: %w", o.ID, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM orders WHERE id = $1)`, o.ID).Scan(&exists); err != nil {
				return fmt.Errorf("update order %s: %w", o.ID, err)
			}
			if !exists {
				return fmt.Errorf("%w: %s", domain.ErrNotFound, o.ID)
			}
			return fmt.Errorf("%w: %s (version %d)", domain.ErrConflict, o.ID, o.Version)
		}
		if code := o.Discount.CouponCode; releaseCoupon && code != "" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE coupons SET redemptions = redemptions - 1 WHERE code = $1 AND redemptions > 0`, code); err != nil {
				return fmt.Errorf("release coupon %s: %w", code, err)
			}
		}
		return appendEvents(ctx, tx, evs)
	})
}

func appendEvents(ctx context.Context, tx *sql.Tx, evs []domain.Event) error {
	for _, ev := range evs {
		m, err := eventcodec.Encode(ctx, ev)
		if err != nil {
			return err
		}
		if err := pgoutbox.Append(ctx, tx, m); err != nil {
			return err
		}
	}
	return nil
}

func (r *OrderRepository) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // no-op after Commit
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *OrderRepository) FindByID(ctx context.Context, id string) (domain.Order, error) {
	// One snapshot for both queries, so a concurrent Update can't mix versions.
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return domain.Order{}, fmt.Errorf("find order %s: %w", id, err)
	}
	defer tx.Rollback()

	o := domain.Order{ID: id}
	var (
		status string
		coupon sql.NullString
		ship   [6]sql.NullString
	)
	a := &o.ShippingAddress
	err = tx.QueryRowContext(ctx, `
		SELECT customer_id, status, failure_reason, version, coupon_code, discount_cents, created_at, updated_at,
		       ship_name, ship_line1, ship_line2, ship_city, ship_postal_code, ship_country
		FROM orders WHERE id = $1`, id,
	).Scan(&o.CustomerID, &status, &o.FailureReason, &o.Version, &coupon, &o.Discount.Cents, &o.CreatedAt, &o.UpdatedAt,
		&ship[0], &ship[1], &ship[2], &ship[3], &ship[4], &ship[5])
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Order{}, fmt.Errorf("%w: %s", domain.ErrNotFound, id)
	}
	if err != nil {
		return domain.Order{}, fmt.Errorf("find order %s: %w", id, err)
	}
	o.Status, o.Discount.CouponCode = domain.Status(status), coupon.String
	o.CreatedAt, o.UpdatedAt = o.CreatedAt.UTC(), o.UpdatedAt.UTC()
	a.Name, a.Line1, a.Line2, a.City, a.PostalCode, a.Country =
		ship[0].String, ship[1].String, ship[2].String, ship[3].String, ship[4].String, ship[5].String

	rows, err := tx.QueryContext(ctx, `
		SELECT product_id, name, quantity, unit_price_cents
		FROM order_items WHERE order_id = $1 ORDER BY line_no`, id)
	if err != nil {
		return domain.Order{}, fmt.Errorf("find order %s items: %w", id, err)
	}
	defer rows.Close()
	for rows.Next() {
		var it domain.Item
		if err := rows.Scan(&it.ProductID, &it.Name, &it.Quantity, &it.UnitPriceCents); err != nil {
			return domain.Order{}, fmt.Errorf("find order %s items: %w", id, err)
		}
		o.Items = append(o.Items, it)
	}
	if err := rows.Err(); err != nil {
		return domain.Order{}, fmt.Errorf("find order %s items: %w", id, err)
	}
	return o, nil
}

// ---- coupons ------------------------------------------------------------------

func (r *OrderRepository) CreateCoupon(ctx context.Context, c domain.Coupon) error {
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO coupons (code, percent_off, amount_off_cents, min_subtotal_cents, expires_at,
		                     max_redemptions, redemptions, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		c.Code, c.PercentOff, c.AmountOffCents, c.MinSubtotalCents, c.ExpiresAt, c.MaxRedemptions, c.Redemptions, c.CreatedAt)
	switch {
	case pg.IsUniqueViolation(err):
		return fmt.Errorf("%w: %s", domain.ErrCouponExists, c.Code)
	case err != nil:
		return fmt.Errorf("create coupon %s: %w", c.Code, err)
	}
	return nil
}

const couponColumns = `code, percent_off, amount_off_cents, min_subtotal_cents, expires_at, max_redemptions, redemptions, created_at`

func scanCoupon(row interface{ Scan(...any) error }) (domain.Coupon, error) {
	var c domain.Coupon
	err := row.Scan(&c.Code, &c.PercentOff, &c.AmountOffCents, &c.MinSubtotalCents, &c.ExpiresAt, &c.MaxRedemptions, &c.Redemptions, &c.CreatedAt)
	c.ExpiresAt, c.CreatedAt = c.ExpiresAt.UTC(), c.CreatedAt.UTC()
	return c, err
}

func (r *OrderRepository) FindCoupon(ctx context.Context, code string) (domain.Coupon, error) {
	c, err := scanCoupon(r.db.QueryRowContext(ctx, `SELECT `+couponColumns+` FROM coupons WHERE code = $1`, code))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return domain.Coupon{}, fmt.Errorf("%w: unknown code %s", domain.ErrCouponInvalid, code)
	case err != nil:
		return domain.Coupon{}, fmt.Errorf("find coupon %s: %w", code, err)
	}
	return c, nil
}

func (r *OrderRepository) ListCoupons(ctx context.Context) ([]domain.Coupon, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+couponColumns+` FROM coupons ORDER BY code COLLATE "C"`)
	if err != nil {
		return nil, fmt.Errorf("list coupons: %w", err)
	}
	defer rows.Close()
	out := []domain.Coupon{}
	for rows.Next() {
		c, err := scanCoupon(rows)
		if err != nil {
			return nil, fmt.Errorf("list coupons: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
