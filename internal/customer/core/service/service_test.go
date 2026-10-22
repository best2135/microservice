package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/drew/microservice/internal/customer/adapter/repository/memory"
	"github.com/drew/microservice/internal/customer/core/domain"
	"github.com/drew/microservice/internal/customer/core/service"
)

type clock struct{ t time.Time }

func (c *clock) Now() time.Time { return c.t }

var (
	t0    = time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	alice = domain.Actor{ID: "alice"}
)

func profile() domain.Profile {
	return domain.Profile{Name: "Alice", Email: "alice@example.com"}
}

func TestUpdateProfile_CreateThenUpdate(t *testing.T) {
	ctx := context.Background()
	clk := &clock{t0}
	svc := service.New(memory.New(), clk)

	c, err := svc.UpdateProfile(ctx, alice, profile())
	if err != nil || c.ID != "alice" || !c.CreatedAt.Equal(t0) {
		t.Fatalf("create = %+v, %v", c, err)
	}
	clk.t = t0.Add(time.Hour)
	p := profile()
	p.Name = "Alice L."
	c, err = svc.UpdateProfile(ctx, alice, p)
	if err != nil || c.Name != "Alice L." || !c.CreatedAt.Equal(t0) || !c.UpdatedAt.Equal(clk.t) {
		t.Fatalf("update = %+v, %v (created_at must be kept)", c, err)
	}
	if _, err := svc.UpdateProfile(ctx, alice, domain.Profile{}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("invalid profile err = %v", err)
	}
}

func TestGet_Authorization(t *testing.T) {
	ctx := context.Background()
	svc := service.New(memory.New(), &clock{t0})
	_, _ = svc.UpdateProfile(ctx, alice, profile())

	if _, err := svc.Get(ctx, alice, "alice"); err != nil {
		t.Fatalf("own profile: %v", err)
	}
	if _, err := svc.Get(ctx, domain.Actor{ID: "ops", Admin: true}, "alice"); err != nil {
		t.Fatalf("admin: %v", err)
	}
	if _, err := svc.Get(ctx, domain.Actor{ID: "bob"}, "alice"); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("stranger err = %v, want ErrForbidden", err)
	}
	if _, err := svc.Lookup(ctx, "nobody"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("lookup missing err = %v", err)
	}
}
