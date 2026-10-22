package postgres

import (
	"context"
	"testing"

	"github.com/drew/microservice/internal/notification/adapter/repository/repotest"
	"github.com/drew/microservice/internal/notification/core/port"
	pg "github.com/drew/microservice/internal/pkg/postgres"
	"github.com/drew/microservice/internal/pkg/postgres/pgtest"
)

func TestRepository(t *testing.T) {
	repotest.Run(t, func(t *testing.T) port.NotificationRepository {
		db := pgtest.DB(t)
		if err := pg.Migrate(context.Background(), db, Migrations); err != nil {
			t.Fatal(err)
		}
		return New(db)
	})
}
