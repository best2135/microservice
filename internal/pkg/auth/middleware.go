package auth

import (
	"context"
	"net/http"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/drew/microservice/internal/pkg/httpx"
)

type (
	ctxKey   struct{}
	tokenKey struct{}
)

// NewContext returns ctx carrying p (the middleware does this; tests may too).
func NewContext(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// WithToken returns ctx carrying the caller's raw bearer token, so a service
// can relay it to another one it calls on the caller's behalf.
func WithToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, tokenKey{}, token)
}

// TokenFromContext returns the raw bearer token stored by Require.
func TokenFromContext(ctx context.Context) (string, bool) {
	t, ok := ctx.Value(tokenKey{}).(string)
	return t, ok && t != ""
}

// FromContext returns the principal stored by Require.
func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}

// Require rejects requests without a valid bearer token (401) and, when
// roles are given, requests whose principal holds none of them (403). The
// principal is stored in the request context for the handler.
func Require(a Authenticator, roles ...string) httpx.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, ok := ParseBearer(r.Header.Get("Authorization"))
			if !ok {
				unauthorized(w, "missing bearer token")
				return
			}
			p, err := a.Authenticate(token)
			if err != nil {
				unauthorized(w, "invalid or expired token")
				return
			}
			trace.SpanFromContext(r.Context()).SetAttributes(attribute.String("user.id", p.Subject))
			if len(roles) > 0 && !hasAny(p, roles) {
				httpx.WriteProblem(w, http.StatusForbidden, "requires role "+strings.Join(roles, " or "))
				return
			}
			next.ServeHTTP(w, r.WithContext(WithToken(NewContext(r.Context(), p), token)))
		})
	}
}

// ParseBearer extracts the token from an "Authorization: Bearer <token>" value.
func ParseBearer(header string) (string, bool) {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return "", false
	}
	return token, true
}

func unauthorized(w http.ResponseWriter, detail string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="microservice"`)
	httpx.WriteProblem(w, http.StatusUnauthorized, detail)
}

func hasAny(p Principal, roles []string) bool {
	for _, r := range roles {
		if p.HasRole(r) {
			return true
		}
	}
	return false
}
