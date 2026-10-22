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
	var o domain.Order
	err := r.readOnly(ctx, func(tx *sql.Tx) error {
		var err error
		if o, err = scanOrder(tx.QueryRowContext(ctx, selectOrder+` WHERE id = $1`, id)); err != nil {
			return err
		}
		items, err := loadItems(ctx, tx, []string{id})
		o.Items = items[id]
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Order{}, fmt.Errorf("%w: %s", domain.ErrNotFound, id)
	}
	if err != nil {
		return domain.Order{}, fmt.Errorf("find order %s: %w", id, err)
	}
	return o, nil
}

func (r *OrderRepository) ListByCustomer(ctx context.Context, customerID string, limit int) ([]domain.Order, error) {
	var orders []domain.Order
	err := r.readOnly(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, selectOrder+`
			WHERE customer_id = $1 ORDER BY created_at DESC, id DESC LIMIT $2`, customerID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			o, err := scanOrder(rows)
			if err != nil {
				return err
			}
			orders, ids = append(orders, o), append(ids, o.ID)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		// Two queries in total, however many orders: no N+1.
		items, err := loadItems(ctx, tx, ids)
		for i := range orders {
			orders[i].Items = items[orders[i].ID]
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list orders of %s: %w", customerID, err)
	}
	return orders, nil
}

// readOnly runs fn in one read-only snapshot, so orders and their items
// can't come from different versions while an Update commits concurrently.
func (r *OrderRepository) readOnly(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(tx)
}

const selectOrder = `
	SELECT id, customer_id, status, failure_reason, version, coupon_code, discount_cents, created_at, updated_at,
	       ship_name, ship_line1, ship_line2, ship_city, ship_postal_code, ship_country
	FROM orders`

// scanOrder reads one selectOrder row (without items).
func scanOrder(row interface{ Scan(...any) error }) (domain.Order, error) {
	var (
		o      domain.Order
		status string
		coupon sql.NullString
		ship   [6]sql.NullString
	)
	if err := row.Scan(&o.ID, &o.CustomerID, &status, &o.FailureReason, &o.Version, &coupon, &o.Discount.Cents,
		&o.CreatedAt, &o.UpdatedAt, &ship[0], &ship[1], &ship[2], &ship[3], &ship[4], &ship[5]); err != nil {
		return domain.Order{}, err
	}
	o.Status, o.Discount.CouponCode = domain.Status(status), coupon.String
	o.CreatedAt, o.UpdatedAt = o.CreatedAt.UTC(), o.UpdatedAt.UTC()
	a := &o.ShippingAddress
	a.Name, a.Line1, a.Line2, a.City, a.PostalCode, a.Country =
		ship[0].String, ship[1].String, ship[2].String, ship[3].String, ship[4].String, ship[5].String
	return o, nil
}

// loadItems returns the items of the given orders, keyed by order ID.
func loadItems(ctx context.Context, tx *sql.Tx, orderIDs []string) (map[string][]domain.Item, error) {
	items := make(map[string][]domain.Item, len(orderIDs))
	if len(orderIDs) == 0 {
		return items, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT order_id, product_id, name, quantity, unit_price_cents
		FROM order_items WHERE order_id = ANY($1) ORDER BY order_id, line_no`, orderIDs)
	if err != nil {
		return nil, fmt.Errorf("items: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			orderID string
			it      domain.Item
		)
		if err := rows.Scan(&orderID, &it.ProductID, &it.Name, &it.Quantity, &it.UnitPriceCents); err != nil {
			return nil, fmt.Errorf("items: %w", err)
		}
		items[orderID] = append(items[orderID], it)
	}
	return items, rows.Err()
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
