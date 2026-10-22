// Package auth authenticates HTTP requests with JWT bearer tokens.
//
// Tokens are signed with Ed25519 (JWT alg "EdDSA"), an asymmetric scheme: the
// issuer keeps the private key, services only hold the public key. A
// compromised service therefore can't mint tokens. In production the issuer
// is an identity provider (Keycloak, Auth0, Cognito...); here it is
// cmd/tokengen. Either way the services' side is the same: verify signature,
// issuer, audience and expiry, then read the subject and roles.
package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/drew/microservice/internal/pkg/env"
)

// RoleAdmin may act on any customer's data and manage the catalogue.
const RoleAdmin = "admin"

// Principal is the authenticated caller.
type Principal struct {
	Subject string // stable user ID; the order service uses it as customer ID
	Roles   []string
}

// HasRole reports whether the principal holds role.
func (p Principal) HasRole(role string) bool { return slices.Contains(p.Roles, role) }

// ErrUnauthenticated is returned for a missing, malformed, expired or
// wrongly signed token. Callers get no further detail, on purpose.
var ErrUnauthenticated = errors.New("unauthenticated")

// Authenticator turns a raw bearer token into a Principal. The middleware
// depends on this interface, so tests can substitute a fake.
type Authenticator interface {
	Authenticate(token string) (Principal, error)
}

type claims struct {
	jwt.RegisteredClaims
	Roles []string `json:"roles,omitempty"`
}

// Verifier checks tokens against a public key.
type Verifier struct {
	key    ed25519.PublicKey
	parser *jwt.Parser
}

var _ Authenticator = (*Verifier)(nil)

// NewVerifier accepts only EdDSA tokens from issuer for audience that carry
// an expiry. Pinning the algorithm prevents "alg: none" and key-confusion
// attacks.
func NewVerifier(key ed25519.PublicKey, issuer, audience string) *Verifier {
	return &Verifier{key: key, parser: jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}),
		jwt.WithIssuer(issuer),
		jwt.WithAudience(audience),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(30*time.Second), // tolerate small clock skew
	)}
}

func (v *Verifier) Authenticate(raw string) (Principal, error) {
	var c claims
	_, err := v.parser.ParseWithClaims(raw, &c, func(*jwt.Token) (any, error) { return v.key, nil })
	if err != nil {
		return Principal{}, fmt.Errorf("%w: %w", ErrUnauthenticated, err)
	}
	if c.Subject == "" {
		return Principal{}, fmt.Errorf("%w: token has no subject", ErrUnauthenticated)
	}
	return Principal{Subject: c.Subject, Roles: c.Roles}, nil
}

// Issuer signs tokens. Only cmd/tokengen and tests use it.
type Issuer struct {
	key              ed25519.PrivateKey
	issuer, audience string
	now              func() time.Time
}

// NewIssuer signs with key as issuer for audience.
func NewIssuer(key ed25519.PrivateKey, issuer, audience string) *Issuer {
	return &Issuer{key: key, issuer: issuer, audience: audience, now: time.Now}
}

// Issue returns a signed token for subject, valid for ttl.
func (i *Issuer) Issue(subject string, roles []string, ttl time.Duration) (string, error) {
	now := i.now()
	return jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    i.issuer,
			Subject:   subject,
			Audience:  jwt.ClaimStrings{i.audience},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		},
		Roles: roles,
	}).SignedString(i.key)
}

// ---- configuration and keys -----------------------------------------------------

// Defaults shared by the services and cmd/tokengen.
const (
	DefaultIssuer   = "microservice-dev"
	DefaultAudience = "microservice"
)

// Config locates the verification key.
type Config struct {
	PublicKeyFile string
	Issuer        string
	Audience      string
}

// LoadConfig reads AUTH_PUBLIC_KEY_FILE, AUTH_ISSUER and AUTH_AUDIENCE.
func LoadConfig(get env.Getter) Config {
	return Config{
		PublicKeyFile: get.String("AUTH_PUBLIC_KEY_FILE", ""),
		Issuer:        get.String("AUTH_ISSUER", DefaultIssuer),
		Audience:      get.String("AUTH_AUDIENCE", DefaultAudience),
	}
}

// Verifier loads the public key. Authentication can't be switched off: a
// service without a key refuses to start.
func (c Config) Verifier() (*Verifier, error) {
	if c.PublicKeyFile == "" {
		return nil, errors.New("auth: AUTH_PUBLIC_KEY_FILE is required (run `make keys`)")
	}
	data, err := os.ReadFile(c.PublicKeyFile)
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	key, err := ParsePublicKeyPEM(data)
	if err != nil {
		return nil, err
	}
	return NewVerifier(key, c.Issuer, c.Audience), nil
}

// GenerateKey creates a new Ed25519 key pair.
func GenerateKey() (ed25519.PublicKey, ed25519.PrivateKey, error) {
	return ed25519.GenerateKey(rand.Reader)
}

// MarshalPublicKeyPEM encodes key as a PKIX "PUBLIC KEY" PEM block.
func MarshalPublicKeyPEM(key ed25519.PublicKey) ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), nil
}

// MarshalPrivateKeyPEM encodes key as a PKCS #8 "PRIVATE KEY" PEM block.
func MarshalPrivateKeyPEM(key ed25519.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// ParsePublicKeyPEM decodes an Ed25519 public key.
func ParsePublicKeyPEM(data []byte) (ed25519.PublicKey, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PUBLIC KEY" {
		return nil, errors.New("auth: expected a PEM \"PUBLIC KEY\" block")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	pub, ok := key.(ed25519.PublicKey)
	if !ok {
		return nil, fmt.Errorf("auth: public key is %T, want Ed25519", key)
	}
	return pub, nil
}

// ParsePrivateKeyPEM decodes an Ed25519 private key.
func ParsePrivateKeyPEM(data []byte) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("auth: expected a PEM \"PRIVATE KEY\" block")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	priv, ok := key.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("auth: private key is %T, want Ed25519", key)
	}
	return priv, nil
}
