package auth_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/drew/microservice/internal/pkg/auth"
)

func keys(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := auth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func TestVerifier(t *testing.T) {
	pub, priv := keys(t)
	_, otherPriv := keys(t)
	v := auth.NewVerifier(pub, "iss", "aud")
	issue := func(key ed25519.PrivateKey, iss, aud string, ttl time.Duration) string {
		tok, err := auth.NewIssuer(key, iss, aud).Issue("alice", []string{"admin"}, ttl)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}

	p, err := v.Authenticate(issue(priv, "iss", "aud", time.Hour))
	if err != nil || p.Subject != "alice" || !p.HasRole("admin") || p.HasRole("root") {
		t.Fatalf("valid token: %+v, %v", p, err)
	}

	// "alg: none": unsigned token claiming to be admin.
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	body := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"mallory","roles":["admin"],"iss":"iss","aud":"aud","exp":9999999999}`))
	// Key confusion: HMAC-signed using the (public!) Ed25519 key as secret.
	hmacForged, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "mallory", "iss": "iss", "aud": "aud", "exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte(pub))
	noExpiry, _ := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{"sub": "alice", "iss": "iss", "aud": "aud"}).SignedString(priv)
	noSubject, _ := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{"iss": "iss", "aud": "aud", "exp": time.Now().Add(time.Hour).Unix()}).SignedString(priv)

	for name, tok := range map[string]string{
		"expired":          issue(priv, "iss", "aud", -time.Hour),
		"signed by others": issue(otherPriv, "iss", "aud", time.Hour),
		"wrong issuer":     issue(priv, "evil", "aud", time.Hour),
		"wrong audience":   issue(priv, "iss", "other-app", time.Hour),
		"alg none":         header + "." + body + ".",
		"hmac confusion":   hmacForged,
		"no expiry":        noExpiry,
		"no subject":       noSubject,
		"garbage":          "not.a.jwt",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := v.Authenticate(tok); !errors.Is(err, auth.ErrUnauthenticated) {
				t.Fatalf("err = %v, want ErrUnauthenticated", err)
			}
		})
	}
}

func TestPEMRoundTrip(t *testing.T) {
	pub, priv := keys(t)
	pubPEM, _ := auth.MarshalPublicKeyPEM(pub)
	privPEM, _ := auth.MarshalPrivateKeyPEM(priv)
	gotPub, err := auth.ParsePublicKeyPEM(pubPEM)
	if err != nil || !gotPub.Equal(pub) {
		t.Fatalf("public key round trip: %v", err)
	}
	gotPriv, err := auth.ParsePrivateKeyPEM(privPEM)
	if err != nil || !gotPriv.Equal(priv) {
		t.Fatalf("private key round trip: %v", err)
	}
	if _, err := auth.ParsePublicKeyPEM(privPEM); err == nil {
		t.Fatal("private key accepted as public key")
	}
}

func TestRequire(t *testing.T) {
	pub, priv := keys(t)
	v := auth.NewVerifier(pub, auth.DefaultIssuer, auth.DefaultAudience)
	iss := auth.NewIssuer(priv, auth.DefaultIssuer, auth.DefaultAudience)
	token := func(roles ...string) string {
		tok, _ := iss.Issue("alice", roles, time.Hour)
		return tok
	}
	var seen auth.Principal
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen, _ = auth.FromContext(r.Context())
		w.WriteHeader(http.StatusNoContent)
	})

	tests := []struct {
		name   string
		header string
		roles  []string
		want   int
	}{
		{"no header", "", nil, http.StatusUnauthorized},
		{"wrong scheme", "Basic " + token(), nil, http.StatusUnauthorized},
		{"bad token", "Bearer nope", nil, http.StatusUnauthorized},
		{"valid", "Bearer " + token(), nil, http.StatusNoContent},
		{"scheme is case-insensitive", "bearer " + token(), nil, http.StatusNoContent},
		{"missing role", "Bearer " + token(), []string{auth.RoleAdmin}, http.StatusForbidden},
		{"has role", "Bearer " + token(auth.RoleAdmin), []string{auth.RoleAdmin}, http.StatusNoContent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			seen = auth.Principal{}
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}
			rec := httptest.NewRecorder()
			auth.Require(v, tt.roles...)(ok).ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tt.want, rec.Body)
			}
			if tt.want == http.StatusUnauthorized && !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Bearer") {
				t.Error("401 without WWW-Authenticate: Bearer")
			}
			if tt.want == http.StatusNoContent && seen.Subject != "alice" {
				t.Errorf("principal not in context: %+v", seen)
			}
		})
	}
}
