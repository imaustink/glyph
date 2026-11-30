package store

import (
	"context"
	"fmt"
	"time"
)

// DesktopHandoffStore records redeemed desktop sign-in handoff tokens so each
// can be redeemed only once across every API replica.
type DesktopHandoffStore interface {
	// Claim marks the token id as redeemed until expiresAt. It reports false
	// when id was already claimed and has not yet expired.
	Claim(ctx context.Context, id string, expiresAt time.Time) (bool, error)
}

type pgDesktopHandoffStore struct{ pool DBPool }

// NewDesktopHandoffStore returns a Postgres-backed DesktopHandoffStore.
func NewDesktopHandoffStore(pool DBPool) DesktopHandoffStore {
	return &pgDesktopHandoffStore{pool: pool}
}

func (s *pgDesktopHandoffStore) Claim(ctx context.Context, id string, expiresAt time.Time) (bool, error) {
	// Housekeeping: rows are only needed until their token expires. An
	// expired token fails signature validation before it gets here, so
	// forgetting its ID can't re-enable it.
	if _, err := s.pool.Exec(ctx, `DELETE FROM desktop_handoffs_used WHERE expires_at < now()`); err != nil {
		return false, fmt.Errorf("desktop handoff cleanup: %w", err)
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO desktop_handoffs_used (id, expires_at) VALUES ($1, $2) ON CONFLICT (id) DO NOTHING`,
		id, expiresAt)
	if err != nil {
		return false, fmt.Errorf("desktop handoff claim: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}
