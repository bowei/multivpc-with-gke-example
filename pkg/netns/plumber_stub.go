//go:build !linux

package netns

import "errors"

var errUnsupportedOS = errors.New("linux netlink plumbing is only supported on Linux")

type stubPlumber struct{}

// NewPlumber returns a stub Plumber on non-Linux operating systems.
func NewPlumber() Plumber {
	return &stubPlumber{}
}

func (s *stubPlumber) EnsureHostVLAN(HostVLANSpec) (string, error) {
	return "", errUnsupportedOS
}

func (s *stubPlumber) DeleteHostVLAN(string, string, int64) error {
	return errUnsupportedOS
}

func (s *stubPlumber) AttachPodInterface(string, PodInterfaceSpec) error {
	return errUnsupportedOS
}
