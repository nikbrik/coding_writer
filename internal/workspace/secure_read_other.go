//go:build !darwin && !linux

package workspace

import "errors"

// Secure root acquisition is implemented with component-wise openat on the
// supported darwin/linux platforms. os.OpenRoot confines relative paths but
// follows symlinks while opening the root name itself, so using it here would
// reintroduce an ancestor-swap escape. Fail closed on other platforms.
func secureReadFile(root, path string) ([]byte, error) {
	return nil, errors.New("secure workspace reads are unsupported on this platform")
}
