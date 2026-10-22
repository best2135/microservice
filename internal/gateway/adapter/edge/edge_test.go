package edge_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/drew/microservice/internal/gateway/adapter/edge"
	"github.com/drew/microservice/internal/gateway/core/ratelimit"
	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/auth/authtest"
)

var keys = authtest.New()

// whoami answers with the principal Guard put in the context.
var whoami = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	p, ok := auth.FromContext(r.Context())
	tok, _ := auth.TokenFromContext(r.Context())
	if !ok {
		_, _ = w.Write([]byte("anonymous"))
		return
	}
	_, _ = w.Write([]byte(p.Subject + " " + tok[:10]))
})

func guarded(limiter edge.Limiter, limited *[]string) http.Handler {
	return edge.Guard(edge.GuardConfig{
		Auth: keys.Verifier, Limiter: limiter, ClientIP: edge.ClientIP(""),
		OnLimited: func(_ context.Context, caller string) { *limited = append(*limited, caller) },
	})(whoami)
}

func send(h http.Handler, authorization, ip string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/v1/products", nil)
	req.RemoteAddr = ip + ":40000"
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestGuard_Tokens(t *testing.T) {
	var limited []string
	h := guarded(ratelimit.New(0, 1, time.Now), &limited)

	if rec := send(h, "", "10.0.0.1"); rec.Code != 200 || rec.Body.String() != "anonymous" {
		t.Errorf("no token: %d %q, want anonymous pass-through", rec.Code, rec.Body)
	}
	alice := keys.Bearer("alice")
	if rec := send(h, alice, "10.0.0.1"); rec.Code != 200 || rec.Body.String() != "alice "+alice[7:17] {
		t.Errorf("valid token: %d %q, want alice and her raw token in the context", rec.Code, rec.Body)
	}
	for name, header := range map[string]string{
		"forged":     "Bearer " + authtest.New().Token("alice"),
		"garbage":    "Bearer not-a-jwt",
		"not bearer": "Basic YWxpY2U6cHc=",
	} {
		rec := send(h, header, "10.0.0.1")
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%s: %d, want 401 with WWW-Authenticate", name, rec.Code)
		}
	}
}

func TestGuard_RateLimitsPerUserAndPerIP(t *testing.T) {
	var limited []string
	h := guarded(ratelimit.New(1, 2, time.Now), &limited) // bursts of 2

	alice, bob := keys.Bearer("alice"), keys.Bearer("bob")
	codes := func(auth, ip string, n int) (out []int) {
		for range n {
			out = append(out, send(h, auth, ip).Code)
		}
		return out
	}
	if got := codes(alice, "10.0.0.1", 3); got[0] != 200 || got[1] != 200 || got[2] != 429 {
		t.Fatalf("alice: %v, want 200 200 429", got)
	}
	// Bob shares alice's IP (an office NAT) but has his own bucket.
	if got := codes(bob, "10.0.0.1", 1); got[0] != 200 {
		t.Errorf("bob behind the same IP: %v", got)
	}
	// Anonymous callers are limited by IP, and bad tokens count too: a
	// flood of junk tokens can't dodge the limit.
	if got := codes("Bearer junk", "10.0.0.9", 3); got[0] != 401 || got[1] != 401 || got[2] != 429 {
		t.Errorf("junk tokens: %v, want 401 401 429", got)
	}
	rec := send(h, alice, "10.0.0.1")
	if rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "rate limit") {
		t.Errorf("429 without Retry-After: %v %s", rec.Header(), rec.Body)
	}
	if strings.Join(limited, ",") != "user,anonymous,user" {
		t.Errorf("OnLimited callers = %v", limited)
	}
}

func TestClientIP(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "192.0.2.10:5555"
	req.Header.Add("X-Forwarded-For", "6.6.6.6, 198.51.100.7") // client-forged entry first

	if got := edge.ClientIP("")(req); got != "192.0.2.10" {
		t.Errorf("peer = %s", got)
	}
	if got := edge.ClientIP("X-Forwarded-For")(req); got != "198.51.100.7" {
		t.Errorf("behind a balancer = %s, want the last (balancer-added) entry", got)
	}
	req.Header.Del("X-Forwarded-For")
	if got := edge.ClientIP("X-Forwarded-For")(req); got != "192.0.2.10" {
		t.Errorf("header missing = %s, want the peer", got)
	}
}

func TestCORS(t *testing.T) {
	h := edge.CORS([]string{"https://shop.example"})(whoami)

	pre := httptest.NewRequest(http.MethodOptions, "/graphql", nil)
	pre.Header.Set("Origin", "https://shop.example")
	pre.Header.Set("Access-Control-Request-Method", "POST")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, pre)
	if rec.Code != http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Origin") != "https://shop.example" ||
		!strings.Contains(rec.Header().Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Errorf("preflight: %d %v", rec.Code, rec.Header())
	}

	evil := httptest.NewRequest(http.MethodGet, "/v1/orders", nil)
	evil.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, evil)
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("other origin got CORS headers: %v", rec.Header())
	}
}

func TestMaxBody(t *testing.T) {
	h := edge.MaxBody(10)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Body.Read(make([]byte, 100)); err != nil && err.Error() != "EOF" {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		}
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("x", 11))))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("11 bytes over a 10 byte limit: %d", rec.Code)
	}
}

func TestStreaming(t *testing.T) {
	ws := httptest.NewRequest(http.MethodGet, "/graphql", nil)
	ws.Header.Set("Upgrade", "websocket")
	sse := httptest.NewRequest(http.MethodPost, "/graphql", nil)
	sse.Header.Set("Accept", "text/event-stream")
	plain := httptest.NewRequest(http.MethodPost, "/graphql", nil)
	if !edge.Streaming(ws) || !edge.Streaming(sse) || edge.Streaming(plain) {
		t.Error("Streaming misclassified a request")
	}
}

// TestDeadline uses a real server: deadlines live on the connection.
func TestDeadline(t *testing.T) {
	srv := httptest.NewServer(edge.Deadline(50 * time.Millisecond)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		_, _ = w.Write([]byte("late"))
	})))
	defer srv.Close()

	if _, err := http.Get(srv.URL); err == nil {
		t.Error("a request past its deadline still got its response")
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL, nil)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("a stream was cut by the deadline: %v", err)
	}
	resp.Body.Close()
}
