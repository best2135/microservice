// Package clock provides the production implementation of the Clock ports.
package clock

import "time"

// System reads the real wall clock, in UTC, truncated to microseconds: that's
// what Postgres timestamptz stores, so a value reads back exactly as written.
type System struct{}

// Now implements the Clock ports used by the services.
func (System) Now() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }
