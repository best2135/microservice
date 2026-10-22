// Package postgres is the PostgreSQL ShipmentRepository; events share the
// shipment's transaction through the outbox.
package postgres

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/drew/microservice/internal/pkg/outbox"
	"github.com/drew/microservice/internal/pkg/outbox/pgoutbox"
	pg "github.com/drew/microservice/internal/pkg/postgres"
	"github.com/drew/microservice/internal/shipping/adapter/eventcodec"
	"github.com/drew/microservice/internal/shipping/core/domain"
	"github.com/drew/microservice/internal/shipping/core/port"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Migrations is the schema this adapter expects; apply with pgoutbox.Migrations.
var Migrations, _ = fs.Sub(migrations, "migrations")

// Repository stores shipments; it embeds the outbox store for the relay.
type Repository struct {
	pgoutbox.Store
	db *sql.DB
}

var (
	_ port.ShipmentRepository = (*Repository)(nil)
	_ outbox.Store            = (*Repository)(nil)
)

// New uses db, which must already be migrated.
func New(db *sql.DB) *Repository { return &Repository{Store: pgoutbox.Store{DB: db}, db: db} }

const columns = `order_id, customer_id, status, ship_name, ship_line1, ship_line2, ship_city, ship_postal_code,
	ship_country, carrier, tracking_number, next_step_at, version, created_at, updated_at`

func nullTime(t time.Time) sql.NullTime { return sql.NullTime{Time: t, Valid: !t.IsZero()} }

func (r *Repository) Insert(ctx context.Context, s domain.Shipment, evs ...domain.Event) error {
	return r.inTx(ctx, func(tx *sql.Tx) error {
		a := s.Address
		_, err := tx.ExecContext(ctx, `INSERT INTO shipments (`+columns+`)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, 0, $13, $14)`,
			s.OrderID, s.CustomerID, string(s.Status), a.Name, a.Line1, a.Line2, a.City, a.PostalCode,
			a.Country, s.Carrier, s.TrackingNumber, nullTime(s.NextStepAt), s.CreatedAt, s.UpdatedAt)
		if pg.IsUniqueViolation(err) {
			return fmt.Errorf("%w: shipment for order %s exists", domain.ErrConflict, s.OrderID)
		}
		if err != nil {
			return err
		}
		return appendEvents(ctx, tx, evs)
	})
}

func (r *Repository) Update(ctx context.Context, s domain.Shipment, evs ...domain.Event) error {
	return r.inTx(ctx, func(tx *sql.Tx) error {
		ok, err := update(ctx, tx, s)
		if ok && s.Status == domain.StatusPacking {
			// Remember who started this shipment, for the courier.
			headers, _ := json.Marshal(traceHeaders(ctx))
			_, err = tx.ExecContext(ctx, `UPDATE shipments SET trace_headers = $2 WHERE order_id = $1`, s.OrderID, headers)
		}
		if err != nil {
			return err
		}
		if !ok {
			if _, err := r.FindByOrder(ctx, s.OrderID); err != nil {
				return err
			}
			return fmt.Errorf("%w: order %s", domain.ErrConflict, s.OrderID)
		}
		return appendEvents(ctx, tx, evs)
	})
}

func update(ctx context.Context, tx *sql.Tx, s domain.Shipment) (bool, error) {
	res, err := tx.ExecContext(ctx, `
		UPDATE shipments SET status = $3, carrier = $4, tracking_number = $5, next_step_at = $6,
		       updated_at = $7, version = version + 1
		WHERE order_id = $1 AND version = $2`,
		s.OrderID, s.Version, string(s.Status), s.Carrier, s.TrackingNumber, nullTime(s.NextStepAt), s.UpdatedAt)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ClaimDue is the courier's query. FOR UPDATE SKIP LOCKED is the standard
// way to run a job queue on Postgres: each replica takes rows nobody else
// holds, so parcels are never moved twice and nobody waits.
func (r *Repository) ClaimDue(ctx context.Context, now time.Time, limit int, fn func(*domain.Shipment) *domain.Event) (int, error) {
	n := 0
	err := r.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+columns+`, trace_headers FROM shipments
			WHERE next_step_at <= $1 ORDER BY next_step_at LIMIT $2 FOR UPDATE SKIP LOCKED`, now, limit)
		if err != nil {
			return err
		}
		var (
			due    []domain.Shipment
			traces []map[string]string
		)
		for rows.Next() {
			var raw []byte
			s, err := scan(rows, &raw)
			if err != nil {
				rows.Close()
				return err
			}
			var h map[string]string
			_ = json.Unmarshal(raw, &h)
			due, traces = append(due, s), append(traces, h)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for i, s := range due {
			ev := fn(&s)
			if _, err := update(ctx, tx, s); err != nil {
				return err
			}
			if ev != nil {
				// The event joins the trace of the request that paid for it.
				evCtx := otel.GetTextMapPropagator().Extract(ctx, propagation.MapCarrier(traces[i]))
				if err := appendEvents(evCtx, tx, []domain.Event{*ev}); err != nil {
					return err
				}
			}
			n++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

func appendEvents(ctx context.Context, tx *sql.Tx, evs []domain.Event) error {
	msgs, err := eventcodec.EncodeAll(ctx, evs)
	if err != nil {
		return err
	}
	return pgoutbox.Append(ctx, tx, msgs...)
}

func (r *Repository) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *Repository) FindByOrder(ctx context.Context, orderID string) (domain.Shipment, error) {
	s, err := scan(r.db.QueryRowContext(ctx, `SELECT `+columns+` FROM shipments WHERE order_id = $1`, orderID))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return domain.Shipment{}, fmt.Errorf("%w: order %s", domain.ErrNotFound, orderID)
	case err != nil:
		return domain.Shipment{}, fmt.Errorf("find shipment %s: %w", orderID, err)
	}
	return s, nil
}

// traceHeaders captures ctx's trace context as a header map.
func traceHeaders(ctx context.Context) map[string]string {
	h := map[string]string{}
	otel.GetTextMapPropagator().Inject(ctx, propagation.MapCarrier(h))
	return h
}

func scan(row interface{ Scan(...any) error }, extra ...any) (domain.Shipment, error) {
	var (
		s      domain.Shipment
		status string
		next   sql.NullTime
	)
	a := &s.Address
	dest := append([]any{&s.OrderID, &s.CustomerID, &status, &a.Name, &a.Line1, &a.Line2, &a.City, &a.PostalCode,
		&a.Country, &s.Carrier, &s.TrackingNumber, &next, &s.Version, &s.CreatedAt, &s.UpdatedAt}, extra...)
	err := row.Scan(dest...)
	s.Status = domain.Status(status)
	if next.Valid {
		s.NextStepAt = next.Time.UTC()
	}
	s.CreatedAt, s.UpdatedAt = s.CreatedAt.UTC(), s.UpdatedAt.UTC()
	return s, err
}
