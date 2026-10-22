// Package tracking issues random carrier tracking numbers.
package tracking

import (
	"crypto/rand"
	"fmt"
	"math/big"

	"github.com/drew/microservice/internal/shipping/core/port"
)

// Random issues numbers like "SP4821097356".
type Random struct{}

var _ port.TrackingNumbers = Random{}

func (Random) NewTrackingNumber() string {
	n, _ := rand.Int(rand.Reader, big.NewInt(1e10))
	return fmt.Sprintf("SP%010d", n.Int64())
}
