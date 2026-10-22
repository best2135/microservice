package id

import (
	"regexp"
	"testing"
)

var uuidV4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestNewUUID(t *testing.T) {
	seen := make(map[string]bool)
	for range 1000 {
		u := NewUUID()
		if !uuidV4.MatchString(u) {
			t.Fatalf("%q is not a v4 UUID", u)
		}
		if seen[u] {
			t.Fatalf("duplicate UUID %q", u)
		}
		seen[u] = true
	}
}

func TestFromKey(t *testing.T) {
	a, b := FromKey("alice", "k1"), FromKey("alice", "k1")
	if a != b || len(a) != 36 {
		t.Fatalf("not stable: %s %s", a, b)
	}
	if FromKey("alice", "k2") == a || FromKey("ali", "cek1") == a || FromKey("bob", "k1") == a {
		t.Fatal("different inputs gave the same id")
	}
}
