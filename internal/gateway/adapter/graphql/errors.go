package graphql

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/99designs/gqlgen/graphql"
	"github.com/vektah/gqlparser/v2/gqlerror"

	"github.com/drew/microservice/internal/gateway/core/domain"
)

// GraphQL answers 200 even when a field fails; the error goes in the
// response's "errors" list with a path to the field. Clients branch on
// extensions.code, so every domain error gets a stable one:
var errorCodes = []struct {
	kind error
	code string
}{
	{domain.ErrUnauthenticated, "UNAUTHENTICATED"},
	{domain.ErrForbidden, "FORBIDDEN"},
	{domain.ErrNotFound, "NOT_FOUND"},
	{domain.ErrInvalidInput, "BAD_USER_INPUT"},
	{domain.ErrConflict, "CONFLICT"},
	{domain.ErrUnavailable, "UNAVAILABLE"},
}

// presentError turns resolver errors into client-facing GraphQL errors.
// Domain errors keep the service's explanation; anything else is a bug or
// an outage the client can't act on, so it is logged in full and shown as
// a generic INTERNAL error (no internal details leak).
func presentError(logger *slog.Logger) graphql.ErrorPresenterFunc {
	return func(ctx context.Context, err error) *gqlerror.Error {
		gerr := graphql.DefaultErrorPresenter(ctx, err)
		for _, c := range errorCodes {
			if errors.Is(err, c.kind) {
				gerr.Message = message(err, c.kind)
				setCode(gerr, c.code)
				return gerr
			}
		}
		var already *gqlerror.Error
		if errors.As(err, &already) && already.Extensions["code"] != nil {
			return gerr // gqlgen's own: GRAPHQL_VALIDATION_FAILED, ...
		}
		if errors.Is(err, context.Canceled) {
			gerr.Message = "request cancelled"
			setCode(gerr, "CANCELLED")
			return gerr
		}
		logger.ErrorContext(ctx, "graphql resolver failed", slog.String("path", gerr.Path.String()), slog.Any("error", err))
		gerr.Message = "internal error"
		setCode(gerr, "INTERNAL")
		return gerr
	}
}

// message is what the service said ("coupon used up") or the kind of error.
func message(err, kind error) string {
	var be *domain.BackendError
	if errors.As(err, &be) && be.Detail != "" {
		return be.Detail
	}
	return kind.Error()
}

func setCode(e *gqlerror.Error, code string) {
	if e.Extensions == nil {
		e.Extensions = map[string]any{}
	}
	e.Extensions["code"] = code
}

// recoverPanic keeps one broken resolver from taking down the connection.
func recoverPanic(logger *slog.Logger) graphql.RecoverFunc {
	return func(ctx context.Context, v any) error {
		logger.ErrorContext(ctx, "graphql resolver panicked", slog.Any("panic", v))
		return fmt.Errorf("panic: %v", v) // presented as INTERNAL
	}
}
