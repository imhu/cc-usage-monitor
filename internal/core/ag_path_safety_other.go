//go:build !windows

package core

import (
	"path/filepath"
	"strings"
)

func isReparsePointOS(string) (bool, error) {
	return false, nil
}

// AGPathsEqual compares two paths using POSIX case-sensitive semantics.
func AGPathsEqual(a, b string) bool {
	ca, okA := CanonicalizeAGPath(a)
	cb, okB := CanonicalizeAGPath(b)
	if okA && okB {
		return ca == cb
	}
	return filepath.Clean(strings.TrimSpace(a)) == filepath.Clean(strings.TrimSpace(b))
}

// AGPathKey returns a normalized deduplication/hash key for a canonical path.
func AGPathKey(canonicalPath string) string {
	return canonicalPath
}
