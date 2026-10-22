// Package postgres is the PostgreSQL inventory repository: products,
// reservations and the outbox, which share transactions. It satisfies the
// same port as the in-memory adapter and passes the same contract tests.
package postgres

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"

	"github.com/drew/microservice/internal/inventory/adapter/eventcodec"
	"github.com/drew/microservice/internal/inventory/core/domain"
	"github.com/drew/microservice/internal/inventory/core/port"
	"github.com/drew/microservice/internal/pkg/outbox"
	"github.com/drew/microservice/internal/pkg/outbox/pgoutbox"
	pg "github.com/drew/microservice/internal/pkg/postgres"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Migrations is the schema this adapter expects; pass it to postgres.Migrate
// together with pgoutbox.Migrations.
var Migrations, _ = fs.Sub(migrations, "migrations")

// ProductRepository stores products and reservations; it embeds the outbox
// store for the relay.
type ProductRepository struct {
	pgoutbox.Store
	db *sql.DB
}

var (
	_ port.ProductRepository = (*ProductRepository)(nil)
	_ outbox.Store           = (*ProductRepository)(nil)
)

// NewProductRepository uses db, which must already be migrated.
func NewProductRepository(db *sql.DB) *ProductRepository {
	return &ProductRepository{Store: pgoutbox.Store{DB: db}, db: db}
}

// Seed inserts products that don't exist yet and leaves existing rows (and
// their current stock) untouched, so it is safe on every start.
func (r *ProductRepository) Seed(ctx context.Context, products ...domain.Product) error {
	for _, p := range products {
		if _, err := r.db.ExecContext(ctx, `
			INSERT INTO products (id, name, price_cents, stock, low_stock_threshold) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (id) DO NOTHING`,
			p.ID, p.Name, p.PriceCents, p.Stock, p.LowStockThreshold,
		); err != nil {
			return fmt.Errorf("seed product %s: %w", p.ID, err)
		}
	}
	return nil
}

func (r *ProductRepository) Create(ctx context.Context, p domain.Product) error {
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO products (id, name, price_cents, stock, low_stock_threshold) VALUES ($1, $2, $3, $4, $5)`,
		p.ID, p.Name, p.PriceCents, p.Stock, p.LowStockThreshold)
	switch {
	case pg.IsUniqueViolation(err):
		return fmt.Errorf("%w: %s", domain.ErrAlreadyExists, p.ID)
	case err != nil:
		return fmt.Errorf("create product %s: %w", p.ID, err)
	}
	return nil
}

const productColumns = `id, name, price_cents, stock, low_stock_threshold`

func scanProduct(row interface{ Scan(...any) error }) (domain.Product, error) {
	var p domain.Product
	err := row.Scan(&p.ID, &p.Name, &p.PriceCents, &p.Stock, &p.LowStockThreshold)
	return p, err
}

func (r *ProductRepository) FindByID(ctx context.Context, id string) (domain.Product, error) {
	p, err := scanProduct(r.db.QueryRowContext(ctx, `SELECT `+productColumns+` FROM products WHERE id = $1`, id))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return domain.Product{}, fmt.Errorf("%w: %s", domain.ErrNotFound, id)
	case err != nil:
		return domain.Product{}, fmt.Errorf("find product %s: %w", id, err)
	}
	return p, nil
}

func (r *ProductRepository) FindMany(ctx context.Context, ids []string) ([]domain.Product, error) {
	return r.query(ctx, `SELECT `+productColumns+` FROM products WHERE id = ANY($1)`, ids)
}

// List returns products sorted by name, then ID. COLLATE "C" compares bytes,
// matching Go's string ordering whatever the database locale is.
func (r *ProductRepository) List(ctx context.Context) ([]domain.Product, error) {
	return r.query(ctx, `SELECT `+productColumns+` FROM products ORDER BY name COLLATE "C", id COLLATE "C"`)
}

func (r *ProductRepository) query(ctx context.Context, q string, args ...any) ([]domain.Product, error) {
	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("query products: %w", err)
	}
	defer rows.Close()
	out := []domain.Product{}
	for rows.Next() {
		p, err := scanProduct(rows)
		if err != nil {
			return nil, fmt.Errorf("query products: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// UpdateForOrder is the reservation unit of work:
//
//  1. pg_advisory_xact_lock on the order ID serialises concurrent handlers
//     of the same order, even when it has no reservation row yet to lock.
//  2. SELECT … FOR UPDATE on the products, in ID order: concurrent orders for
//     the same products queue instead of overselling, and can't deadlock.
//  3. fn decides; then products, reservation and outbox events are written
//     together, or not at all.
func (r *ProductRepository) UpdateForOrder(ctx context.Context, orderID string, ids []string, fn port.ReservationFunc) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("update for order %s: %w", orderID, err)
	}
	defer tx.Rollback() // no-op after Commit; undoes everything if fn fails

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('reservation:' || $1))`, orderID); err != nil {
		return fmt.Errorf("lock order %s: %w", orderID, err)
	}
	existing, err := findReservation(ctx, tx, orderID)
	switch {
	case errors.Is(err, domain.ErrNotFound):
	case err != nil:
		return err
	default:
		for _, l := range existing.Lines {
			ids = append(ids, l.ProductID)
		}
	}

	rows, err := tx.QueryContext(ctx, `SELECT `+productColumns+` FROM products WHERE id = ANY($1) ORDER BY id FOR UPDATE`, ids)
	if err != nil {
		return fmt.Errorf("lock products: %w", err)
	}
	working := map[string]*domain.Product{}
	for rows.Next() {
		p, err := scanProduct(rows)
		if err != nil {
			rows.Close()
			return fmt.Errorf("lock products: %w", err)
		}
		working[p.ID] = &p
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("lock products: %w", err)
	}

	next, evs, err := fn(existing, working)
	if err != nil || next == nil {
		return err
	}

	for _, p := range working {
		if _, err := tx.ExecContext(ctx, `UPDATE products SET stock = $2 WHERE id = $1`, p.ID, p.Stock); err != nil {
			return fmt.Errorf("update product %s: %w", p.ID, err)
		}
	}
	lines, err := json.Marshal(toLinesJSON(next.Lines))
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO reservations (order_id, status, reason, product_id, lines, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (order_id) DO UPDATE SET
		    status = EXCLUDED.status, reason = EXCLUDED.reason, product_id = EXCLUDED.product_id,
		    lines = EXCLUDED.lines, updated_at = EXCLUDED.updated_at`,
		orderID, string(next.Status), next.Reason, next.ProductID, lines, next.UpdatedAt,
	); err != nil {
		return fmt.Errorf("save reservation %s: %w", orderID, err)
	}
	msgs, err := eventcodec.EncodeAll(ctx, evs)
	if err != nil {
		return err
	}
	if err := pgoutbox.Append(ctx, tx, msgs...); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *ProductRepository) FindReservation(ctx context.Context, orderID string) (domain.Reservation, error) {
	res, err := findReservation(ctx, r.db, orderID)
	if err != nil {
		return domain.Reservation{}, err
	}
	return *res, nil
}

type querier interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
}

func findReservation(ctx context.Context, q querier, orderID string) (*domain.Reservation, error) {
	res := &domain.Reservation{OrderID: orderID}
	var (
		status string
		lines  []byte
	)
	err := q.QueryRowContext(ctx,
		`SELECT status, reason, product_id, lines, updated_at FROM reservations WHERE order_id = $1`, orderID,
	).Scan(&status, &res.Reason, &res.ProductID, &lines, &res.UpdatedAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, fmt.Errorf("%w: no reservation for order %s", domain.ErrNotFound, orderID)
	case err != nil:
		return nil, fmt.Errorf("find reservation %s: %w", orderID, err)
	}
	var js []lineJSON
	if err := json.Unmarshal(lines, &js); err != nil {
		return nil, fmt.Errorf("reservation %s lines: %w", orderID, err)
	}
	for _, l := range js {
		res.Lines = append(res.Lines, domain.StockLine{ProductID: l.ProductID, Quantity: l.Quantity})
	}
	res.Status, res.UpdatedAt = domain.ReservationStatus(status), res.UpdatedAt.UTC()
	return res, nil
}

type lineJSON struct {
	ProductID string `json:"product_id"`
	Quantity  int    `json:"quantity"`
}

func toLinesJSON(lines []domain.StockLine) []lineJSON {
	out := make([]lineJSON, len(lines))
	for i, l := range lines {
		out[i] = lineJSON{l.ProductID, l.Quantity}
	}
	return out
}
