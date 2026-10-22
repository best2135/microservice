// Command tokengen is a development stand-in for an identity provider. It
// creates the signing key pair and issues tokens the services accept.
//
//	tokengen keygen -dir deployments/secrets
//	tokengen token  -key deployments/secrets/auth_private.pem -sub alice [-roles admin] [-ttl 1h]
//
// Services only ever see auth_public.pem. In production, delete this tool and
// point AUTH_PUBLIC_KEY_FILE/AUTH_ISSUER/AUTH_AUDIENCE at your real IdP.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/drew/microservice/internal/pkg/auth"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "tokengen:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: tokengen keygen|token [flags]")
	}
	switch args[0] {
	case "keygen":
		return keygen(args[1:])
	case "token":
		return token(args[1:])
	default:
		return fmt.Errorf("unknown command %q (want keygen or token)", args[0])
	}
}

func keygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	dir := fs.String("dir", "deployments/secrets", "output directory")
	force := fs.Bool("force", false, "overwrite existing keys")
	if err := fs.Parse(args); err != nil {
		return err
	}
	privPath, pubPath := filepath.Join(*dir, "auth_private.pem"), filepath.Join(*dir, "auth_public.pem")
	if _, err := os.Stat(privPath); err == nil && !*force {
		fmt.Println("keys already exist in", *dir, "(use -force to replace them)")
		return nil
	}

	pub, priv, err := auth.GenerateKey()
	if err != nil {
		return err
	}
	privPEM, err := auth.MarshalPrivateKeyPEM(priv)
	if err != nil {
		return err
	}
	pubPEM, err := auth.MarshalPublicKeyPEM(pub)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(privPath, privPEM, 0o600); err != nil {
		return err
	}
	// World-readable: the distroless containers run as a different user.
	if err := os.WriteFile(pubPath, pubPEM, 0o644); err != nil {
		return err
	}
	fmt.Println("wrote", privPath, "and", pubPath)
	return nil
}

func token(args []string) error {
	fs := flag.NewFlagSet("token", flag.ContinueOnError)
	keyPath := fs.String("key", "deployments/secrets/auth_private.pem", "private key")
	sub := fs.String("sub", "", "subject (user ID); required")
	roles := fs.String("roles", "", "comma-separated roles, e.g. admin")
	ttl := fs.Duration("ttl", time.Hour, "lifetime")
	issuer := fs.String("iss", auth.DefaultIssuer, "issuer")
	audience := fs.String("aud", auth.DefaultAudience, "audience")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sub == "" {
		return errors.New("-sub is required")
	}
	data, err := os.ReadFile(*keyPath)
	if err != nil {
		return fmt.Errorf("%w (run `make keys`)", err)
	}
	key, err := auth.ParsePrivateKeyPEM(data)
	if err != nil {
		return err
	}
	var roleList []string
	if *roles != "" {
		roleList = strings.Split(*roles, ",")
	}
	tok, err := auth.NewIssuer(key, *issuer, *audience).Issue(*sub, roleList, *ttl)
	if err != nil {
		return err
	}
	fmt.Println(tok)
	return nil
}
