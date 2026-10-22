package postgres

import (
	"context"
	"testing"

	"github.com/drew/microservice/internal/payment/adapter/repository/repotest"
	"github.com/drew/microservice/internal/pkg/outbox/pgoutbox"
	pg "github.com/drew/microservice/internal/pkg/postgres"
	"github.com/drew/microservice/internal/pkg/postgres/pgtest"
)

func TestRepository(t *testing.T) {
	repotest.Run(t, func(t *testing.T) repotest.Repo {
		db := pgtest.DB(t)
		if err := pg.Migrate(context.Background(), db, Migrations, pgoutbox.Migrations); err != nil {
			t.Fatal(err)
		}
		return New(db)
	})
}
