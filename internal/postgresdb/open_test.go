//go:build !nopostgresql

package postgresdb

import (
	"testing"
	"time"

	"github.com/chirino/memory-service/internal/testutil/testpg"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestOpenReturnsTimestamptzInUTC(t *testing.T) {
	dsn := testpg.StartPostgres(t)

	original := time.Local
	time.Local = time.FixedZone("test-local", -5*60*60)
	t.Cleanup(func() { time.Local = original })

	for name, dsn := range map[string]string{
		"default":      dsn,
		"dsn timezone": dsn + "&timezone=America/New_York",
	} {
		t.Run(name, func(t *testing.T) {
			db, err := Open(dsn, &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { _ = sqlDB.Close() })

			want := time.Date(2026, 1, 2, 3, 4, 5, 6000, time.UTC)
			var row struct{ At time.Time }
			require.NoError(t, db.Raw("SELECT ?::timestamptz AS at", want).Scan(&row).Error)
			require.Equal(t, want, row.At)
		})
	}
}
