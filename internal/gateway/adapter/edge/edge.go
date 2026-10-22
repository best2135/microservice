// Package edge is the gateway's HTTP front door: the checks every request
// passes before it is proxied or handled by GraphQL.
//
//	CORS ─▶ body limit ─▶ Guard (token check + rate limit) ─▶ routes
//
// CORS comes first so browser preflights (which carry no token) are answered
// without being rate limited or rejected.
package edge

import (
	"context"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/httpx"
)

// Limiter is the rate limiter Guard consults (ratelimit.Limiter).
type Limiter interface {
	Allow(key string) (ok bool, retryAfter time.Duration)
}

// GuardConfig configures Guard.
type GuardConfig struct {
	Auth    auth.Authenticator
	Limiter Limiter
	// ClientIP identifies anonymous callers; see ClientIP.
	ClientIP func(*http.Request) string
	// OnLimited is called for every request refused with 429 (metrics).
	OnLimited func(ctx context.Context, caller string)
}

// Guard checks the bearer token, if there is one, and applies the rate
// limit, keyed by user when the token is valid and by client IP otherwise.
//
//   - No token: passes through anonymously. Public endpoints (the catalogue)
//     work; the services answer 401 for the rest.
//   - Invalid or expired token: 401 here, so junk never reaches a service.
//     It is still counted against the IP's limit first, so flooding the
//     gateway with bad tokens is throttled like anything else.
//   - Valid token: the principal and raw token go into the context, for
//     GraphQL resolvers to call the services as this user. The REST proxy
//     forwards the Authorization header untouched and every service
//     verifies it again (defence in depth: the gateway is not the only lock).
func Guard(cfg GuardConfig) httpx.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var (
				p        auth.Principal
				token    string
				hasToken bool
				authErr  error
			)
			if h := r.Header.Get("Authorization"); h != "" {
				token, hasToken = auth.ParseBearer(h)
				if hasToken {
					p, authErr = cfg.Auth.Authenticate(token)
				} else {
					authErr = auth.ErrUnauthenticated
				}
			}

			key, caller := "ip:"+cfg.ClientIP(r), "anonymous"
			if hasToken && authErr == nil {
				key, caller = "user:"+p.Subject, "user"
			}
			if ok, wait := cfg.Limiter.Allow(key); !ok {
				if cfg.OnLimited != nil {
					cfg.OnLimited(r.Context(), caller)
				}
				w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
				httpx.WriteProblem(w, http.StatusTooManyRequests, "rate limit exceeded, slow down")
				return
			}

			if authErr != nil {
				w.Header().Set("WWW-Authenticate", `Bearer realm="microservice"`)
				httpx.WriteProblem(w, http.StatusUnauthorized, "invalid or expired token")
				return
			}
			if hasToken {
				r = r.WithContext(auth.WithToken(auth.NewContext(r.Context(), p), token))
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ClientIP returns a function that finds the caller's IP address. With an
// empty header it uses the TCP peer, which is right when clients connect to
// the gateway directly. Behind a load balancer the peer is the balancer, so
// name the header it sets (X-Forwarded-For): the last entry is the address
// the balancer itself saw, the only one a client can't forge.
func ClientIP(header string) func(*http.Request) string {
	return func(r *http.Request) string {
		if header != "" {
			if v := r.Header.Values(header); len(v) > 0 {
				parts := strings.Split(v[len(v)-1], ",")
				if ip := strings.TrimSpace(parts[len(parts)-1]); ip != "" {
					return ip
				}
			}
		}
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			return r.RemoteAddr
		}
		return host
	}
}

// CORS lets browser apps on the allowed origins call the gateway. Requests
// from other origins get no CORS headers, so the browser blocks them (the
// request may still arrive: CORS protects the user's browser, it is not
// authentication).
func CORS(allowed []string) httpx.Middleware {
	allowAll := slices.Contains(allowed, "*")
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			if origin == "" || (!allowAll && !slices.Contains(allowed, origin)) {
				next.ServeHTTP(w, r)
				return
			}
			h := w.Header()
			h.Add("Vary", "Origin")
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Access-Control-Allow-Credentials", "true") // the refresh-token cookie (M10)
			h.Set("Access-Control-Expose-Headers", "Location, Retry-After, X-Request-ID")

			if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
				h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key, X-Request-ID")
				h.Set("Access-Control-Max-Age", "600")
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// Deadline bounds how long an ordinary request may take to be read and
// answered. The gateway's http.Server sets no ReadTimeout/WriteTimeout:
// those would also apply to WebSocket and SSE connections, which are meant
// to stay open, and kill every live subscription after a few seconds.
// Streams get their deadlines cleared instead (a keep-alive connection may
// still carry one from the previous request).
func Deadline(d time.Duration) httpx.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var deadline time.Time // zero: none
			if !Streaming(r) {
				deadline = time.Now().Add(d)
			}
			rc := http.NewResponseController(w)
			_ = rc.SetReadDeadline(deadline)
			_ = rc.SetWriteDeadline(deadline)
			next.ServeHTTP(w, r)
		})
	}
}

// Streaming reports whether r opens a long-lived stream: a WebSocket
// upgrade or a server-sent-events subscription.
func Streaming(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		strings.Contains(r.Header.Get("Accept"), "text/event-stream")
}

// MaxBody caps request bodies, so one client can't make the gateway buffer
// (or forward) an unbounded upload.
func MaxBody(n int64) httpx.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ContentLength > n {
				httpx.WriteProblem(w, http.StatusRequestEntityTooLarge, "request body too large")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, n)
			next.ServeHTTP(w, r)
		})
	}
}
