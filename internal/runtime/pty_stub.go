//go:build !linux

package runtime

// MakeRaw is a no-op on non-Linux hosts where interactive Universe PTYs are not supported.
func MakeRaw(_ uintptr) (func(), error) {
	return func() {}, nil
}
