package memory

import (
	"testing"

	"github.com/drew/microservice/internal/notification/adapter/repository/repotest"
	"github.com/drew/microservice/internal/notification/core/port"
)

func TestRepository(t *testing.T) {
	repotest.Run(t, func(*testing.T) port.NotificationRepository { return New() })
}
