package grpc

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFormatTimestampConvertsToUTC(t *testing.T) {
	local := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("test-local", -5*60*60))
	require.Equal(t, "2026-01-02T08:04:05Z", formatTimestamp(local))
}
