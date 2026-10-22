// Package id generates random RFC 9562 version 4 UUIDs using only the
// standard library.
package id

import (
	"crypto/rand"
	"crypto/sha256"
	"fmt"
)

// NewUUID returns a random UUIDv4 string such as
// "3f1c2e8a-9b4d-4c6e-8a1f-0d2b7e9c5a13".
func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])      // crypto/rand.Read never returns an error.
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 9562 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Generator is the stateless default implementation of an ID-generator port.
type Generator struct{}

// NewID implements the IDGenerator ports used by the services.
func (Generator) NewID() string { return NewUUID() }

// FromKey derives a stable UUID-shaped ID from parts: the same parts always
// give the same ID. Used for idempotency: a retried request carrying the
// same Idempotency-Key maps to the same order instead of creating another.
func FromKey(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0}) // separator, so ("ab","c") != ("a","bc")
	}
	b := h.Sum(nil)[:16]
	b[6] = (b[6] & 0x0f) | 0x80 // version 8: custom (RFC 9562)
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// IDFor implements the IDGenerator ports' keyed variant.
func (Generator) IDFor(parts ...string) string { return FromKey(parts...) }
