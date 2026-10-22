// Package postgres is the PostgreSQL CustomerRepository.
package postgres

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"

	"github.com/drew/microservice/internal/customer/core/domain"
	"github.com/drew/microservice/internal/customer/core/port"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Migrations is the schema this adapter expects; pass it to postgres.Migrate.
var Migrations, _ = fs.Sub(migrations, "migrations")

// Repository stores profiles in the customers table.
type Repository struct{ db *sql.DB }

var _ port.CustomerRepository = (*Repository)(nil)

// New uses db, which must already be migrated.
func New(db *sql.DB) *Repository { return &Repository{db: db} }

func (r *Repository) FindByID(ctx context.Context, id string) (domain.Customer, error) {
	c := domain.Customer{ID: id}
	var name, line1, line2, city, postal, country sql.NullString
	err := r.db.QueryRowContext(ctx, `
		SELECT name, email, created_at, updated_at,
		       ship_name, ship_line1, ship_line2, ship_city, ship_postal_code, ship_country
		FROM customers WHERE id = $1`, id,
	).Scan(&c.Name, &c.Email, &c.CreatedAt, &c.UpdatedAt, &name, &line1, &line2, &city, &postal, &country)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return domain.Customer{}, fmt.Errorf("%w: %s", domain.ErrNotFound, id)
	case err != nil:
		return domain.Customer{}, fmt.Errorf("find customer %s: %w", id, err)
	}
	c.CreatedAt, c.UpdatedAt = c.CreatedAt.UTC(), c.UpdatedAt.UTC()
	if line1.Valid {
		c.ShippingAddress = &domain.Address{
			Name: name.String, Line1: line1.String, Line2: line2.String,
			City: city.String, PostalCode: postal.String, Country: country.String,
		}
	}
	return c, nil
}

func (r *Repository) Save(ctx context.Context, c domain.Customer) error {
	var a domain.Address
	has := c.ShippingAddress != nil
	if has {
		a = *c.ShippingAddress
	}
	opt := func(s string) sql.NullString { return sql.NullString{String: s, Valid: has} }
	if _, err := r.db.ExecContext(ctx, `
		INSERT INTO customers (id, name, email, created_at, updated_at,
		                       ship_name, ship_line1, ship_line2, ship_city, ship_postal_code, ship_country)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (id) DO UPDATE SET
		    name = EXCLUDED.name, email = EXCLUDED.email, updated_at = EXCLUDED.updated_at,
		    ship_name = EXCLUDED.ship_name, ship_line1 = EXCLUDED.ship_line1, ship_line2 = EXCLUDED.ship_line2,
		    ship_city = EXCLUDED.ship_city, ship_postal_code = EXCLUDED.ship_postal_code,
		    ship_country = EXCLUDED.ship_country`,
		c.ID, c.Name, c.Email, c.CreatedAt, c.UpdatedAt,
		opt(a.Name), opt(a.Line1), opt(a.Line2), opt(a.City), opt(a.PostalCode), opt(a.Country),
	); err != nil {
		return fmt.Errorf("save customer %s: %w", c.ID, err)
	}
	return nil
}
