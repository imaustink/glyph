package integration

import (
	"context"
	"testing"
	"time"

	"github.com/glyph/api/internal/store"
	"github.com/stretchr/testify/require"
)

// Desktop sign-in handoff tokens are single-use across every API replica, so
// redeemed IDs live in Postgres (migration 000028). Two store instances over
// the same database stand in for two replicas.
func TestDesktopHandoffStore_Postgres(t *testing.T) {
	t.Parallel()
	pool := startMigrationDB(t)
	applyMigrations(t, pool, "000001", "999999")
	ctx := context.Background()
	replicaA, replicaB := store.NewDesktopHandoffStore(pool), store.NewDesktopHandoffStore(pool)

	t.Run("ClaimedOnceAcrossReplicas", func(t *testing.T) {
		exp := time.Now().Add(2 * time.Minute)
		ok, err := replicaA.Claim(ctx, "jti-1", exp)
		require.NoError(t, err)
		require.True(t, ok, "first claim")

		ok, err = replicaB.Claim(ctx, "jti-1", exp)
		require.NoError(t, err)
		require.False(t, ok, "replay on another replica")

		ok, err = replicaA.Claim(ctx, "jti-1", exp)
		require.NoError(t, err)
		require.False(t, ok, "replay on the same replica")
	})

	t.Run("ExpiredRowsAreDeleted", func(t *testing.T) {
		ok, err := replicaA.Claim(ctx, "jti-old", time.Now().Add(-time.Minute))
		require.NoError(t, err)
		require.True(t, ok)

		_, err = replicaB.Claim(ctx, "jti-2", time.Now().Add(2*time.Minute))
		require.NoError(t, err)

		var n int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FROM desktop_handoffs_used WHERE id = 'jti-old'`).Scan(&n))
		require.Zero(t, n, "expired claim should be cleaned up")
	})
}
