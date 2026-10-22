// Package env reads typed configuration values from environment variables
// (12-factor style). Lookups go through a Getter so config loading is
// testable without touching the real process environment.
package env

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Getter looks up a variable; os.LookupEnv satisfies it.
type Getter func(key string) (string, bool)

// OS is the Getter backed by the process environment.
var OS Getter = os.LookupEnv

// String returns the variable or def when unset/empty.
func (g Getter) String(key, def string) string {
	if v, ok := g(key); ok && v != "" {
		return v
	}
	return def
}

// Duration parses a Go duration ("5s", "250ms") or returns def when unset.
func (g Getter) Duration(key string, def time.Duration) (time.Duration, error) {
	v, ok := g(key)
	if !ok || v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("env %s: %w", key, err)
	}
	return d, nil
}

// Map returns a Getter over a fixed map; handy in tests.
func Map(m map[string]string) Getter {
	return func(key string) (string, bool) {
		v, ok := m[key]
		return v, ok
	}
}

// Int64 parses a base-10 integer or returns def when unset.
func (g Getter) Int64(key string, def int64) (int64, error) {
	v, ok := g(key)
	if !ok || v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("env %s: %w", key, err)
	}
	return n, nil
}

// Bool parses true/false (also 1/0, t/f) or returns def when unset.
func (g Getter) Bool(key string, def bool) (bool, error) {
	v, ok := g(key)
	if !ok || v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("env %s: %w", key, err)
	}
	return b, nil
}

// List splits a comma-separated value, trimming spaces and dropping empty
// entries, or returns def when unset.
func (g Getter) List(key string, def []string) []string {
	v, ok := g(key)
	if !ok || v == "" {
		return def
	}
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Float parses a decimal number or returns def when unset.
func (g Getter) Float(key string, def float64) (float64, error) {
	v, ok := g(key)
	if !ok || v == "" {
		return def, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, fmt.Errorf("env %s: %w", key, err)
	}
	return f, nil
}
