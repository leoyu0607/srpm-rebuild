//go:build !linux && !darwin

package store

// Lock 在不支援 flock 的平台上不做任何事。
func (s *Store) Lock() (func(), error) { return func() {}, nil }
