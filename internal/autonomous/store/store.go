package store

import (
	"errors"
	"fmt"
	"os"

	l1store "github.com/prometeucorp/open-litchi/internal/store"
)

// Store is the Layer 2 Autonomous Runner repository wrapping the shared Layer 1
// SQLite *store.Store and owning the on-disk artifacts directory.
type Store struct {
	base        *l1store.Store
	artifactDir string
}

// New constructs a Layer 2 Store backed by base and artifactDir.
func New(base *l1store.Store, artifactDir string) (*Store, error) {
	if base == nil {
		return nil, errors.New("autonomous store requires non-nil base store")
	}
	if artifactDir != "" {
		if err := os.MkdirAll(artifactDir, 0o755); err != nil {
			return nil, fmt.Errorf("create artifact dir: %w", err)
		}
	}
	return &Store{
		base:        base,
		artifactDir: artifactDir,
	}, nil
}

// Base returns the underlying Layer 1 *store.Store.
func (s *Store) Base() *l1store.Store {
	return s.base
}

// ArtifactDir returns the configured on-disk directory for L2 run artifacts.
func (s *Store) ArtifactDir() string {
	return s.artifactDir
}
