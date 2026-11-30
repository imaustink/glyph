package memstore

import (
	"context"
	"sync"
	"time"

	"github.com/glyph/api/internal/store"
)

type desktopHandoffStore struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

// NewDesktopHandoffStore returns an in-memory DesktopHandoffStore. It only
// enforces single use within one process, so it is for tests.
func NewDesktopHandoffStore() store.DesktopHandoffStore {
	return &desktopHandoffStore{seen: make(map[string]time.Time)}
}

func (s *desktopHandoffStore) Claim(_ context.Context, id string, expiresAt time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, exp := range s.seen {
		if now.After(exp) {
			delete(s.seen, k)
		}
	}
	if _, dup := s.seen[id]; dup {
		return false, nil
	}
	s.seen[id] = expiresAt
	return true, nil
}
