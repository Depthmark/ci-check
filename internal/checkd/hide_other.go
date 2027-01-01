//go:build !linux

package checkd

// Hide does nothing here: check pods run Linux.
func Hide() error { return nil }
