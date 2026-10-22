// Package authtest mints real tokens for tests with a throwaway key pair.
// It panics on failure, which can only mean a broken test setup.
package authtest

import (
	"time"

	"github.com/drew/microservice/internal/pkg/auth"
)

// Keys is a verifier plus an issuer of tokens it accepts.
type Keys struct {
	Verifier *auth.Verifier
	issuer   *auth.Issuer
}

// New generates a fresh key pair.
func New() *Keys {
	pub, priv, err := auth.GenerateKey()
	if err != nil {
		panic(err)
	}
	return &Keys{
		Verifier: auth.NewVerifier(pub, auth.DefaultIssuer, auth.DefaultAudience),
		issuer:   auth.NewIssuer(priv, auth.DefaultIssuer, auth.DefaultAudience),
	}
}

// Token returns a one-hour token for subject with roles.
func (k *Keys) Token(subject string, roles ...string) string {
	tok, err := k.issuer.Issue(subject, roles, time.Hour)
	if err != nil {
		panic(err)
	}
	return tok
}

// Bearer returns the Authorization header value for subject.
func (k *Keys) Bearer(subject string, roles ...string) string {
	return "Bearer " + k.Token(subject, roles...)
}
