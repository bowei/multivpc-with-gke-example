package dra

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/bowei/gke-vm-vpc-span/pkg/netns"
)

var claimsBucket = []byte("prepared_claims")

// PreparedClaim is persisted in bbolt during NodePrepareResources and consumed by the NRI plugin.
type PreparedClaim struct {
	ClaimUID       string                   `json:"claimUID"`
	ClaimNamespace string                   `json:"claimNamespace"`
	ClaimName      string                   `json:"claimName"`
	PodUIDs        []string                 `json:"podUIDs"`
	Interfaces     []netns.PodInterfaceSpec `json:"interfaces"`
}

// Store persists prepared DRA claims locally on the Node using bbolt.
type Store struct {
	db *bolt.DB
}

// OpenStore opens or creates the bbolt database at path.
func OpenStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create state dir for %s: %w", path, err)
	}
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("open bbolt store %s: %w", path, err)
	}
	err = db.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucketIfNotExists(claimsBucket)
		return err
	})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init bbolt bucket: %w", err)
	}
	return &Store{db: db}, nil
}

// Close closes the underlying bbolt database.
func (s *Store) Close() error {
	return s.db.Close()
}

// Put saves or overwrites a PreparedClaim keyed by ClaimUID.
func (s *Store) Put(claim PreparedClaim) error {
	data, err := json.Marshal(&claim)
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(claimsBucket).Put([]byte(claim.ClaimUID), data)
	})
}

// Get retrieves a PreparedClaim by ClaimUID. Returns (nil, nil) if not found.
func (s *Store) Get(claimUID string) (*PreparedClaim, error) {
	var out *PreparedClaim
	err := s.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket(claimsBucket).Get([]byte(claimUID))
		if raw == nil {
			return nil
		}
		var c PreparedClaim
		if err := json.Unmarshal(raw, &c); err != nil {
			return err
		}
		out = &c
		return nil
	})
	return out, err
}

// Delete removes a PreparedClaim by ClaimUID (idempotent).
func (s *Store) Delete(claimUID string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(claimsBucket).Delete([]byte(claimUID))
	})
}

// ListByPodUID returns all PreparedInterface specs associated with the given Kubernetes Pod UID.
func (s *Store) ListByPodUID(podUID string) ([]netns.PodInterfaceSpec, error) {
	var out []netns.PodInterfaceSpec
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(claimsBucket).ForEach(func(_, v []byte) error {
			var c PreparedClaim
			if err := json.Unmarshal(v, &c); err != nil {
				return err
			}
			if slices.Contains(c.PodUIDs, podUID) {
				out = append(out, c.Interfaces...)
			}
			return nil
		})
	})
	return out, err
}
