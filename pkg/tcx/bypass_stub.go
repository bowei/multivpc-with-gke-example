//go:build !linux

package tcx

type stubManager struct{}

// NewManager returns a no-op TCX manager on non-Linux operating systems.
func NewManager(mode, _ string) (Manager, error) {
	if err := ValidateMode(mode); err != nil {
		return nil, err
	}
	return &stubManager{}, nil
}

func (s *stubManager) Sync([]ParentVLANSet) error { return nil }
func (s *stubManager) EnsureHead() error          { return nil }
func (s *stubManager) Close() error               { return nil }
