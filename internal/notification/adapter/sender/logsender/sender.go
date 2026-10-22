// Package logsender is a Sender that writes the notification to the log
// instead of emailing it. Swap in an SMTP or SES adapter for real delivery;
// the core only knows port.Sender.
package logsender

import (
	"context"
	"log/slog"

	"github.com/drew/microservice/internal/notification/core/domain"
	"github.com/drew/microservice/internal/notification/core/port"
)

// Sender logs each notification at info level.
type Sender struct{ Logger *slog.Logger }

var _ port.Sender = Sender{}

func (s Sender) Send(ctx context.Context, n domain.Notification) error {
	to := n.Email
	if n.Audience == domain.AudienceAdmins {
		to = "admins (ops channel)"
	}
	s.Logger.InfoContext(ctx, "notification sent",
		slog.String("channel", "email (simulated)"), slog.String("to", to),
		slog.String("kind", string(n.Kind)), slog.String("order_id", n.OrderID), slog.String("message", n.Message))
	return nil
}
