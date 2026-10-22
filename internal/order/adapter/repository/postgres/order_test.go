package postgres

import (
	"context"
	"testing"

	"github.com/drew/microservice/internal/order/adapter/repository/repotest"
	"github.com/drew/microservice/internal/pkg/outbox/pgoutbox"
	pg "github.com/drew/microservice/internal/pkg/postgres"
	"github.com/drew/microservice/internal/pkg/postgres/pgtest"
)

func TestOrderRepository(t *testing.T) {
	repotest.Run(t, func(t *testing.T) repotest.Repo {
		db := pgtest.DB(t)
		if err := pg.Migrate(context.Background(), db, Migrations, pgoutbox.Migrations); err != nil {
			t.Fatal(err)
		}
		return NewOrderRepository(db)
	})
}

func TestMigrate_Idempotent(t *testing.T) {
	db := pgtest.DB(t)
	for range 2 {
		if err := pg.Migrate(context.Background(), db, Migrations, pgoutbox.Migrations); err != nil {
			t.Fatal(err)
		}
	}
}
