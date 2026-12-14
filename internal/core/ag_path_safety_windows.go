//go:build windows

package core

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func isReparsePointOS(path string) (bool, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	attrs, err := windows.GetFileAttributes(p)
	if err != nil {
		return false, err
	}
	if attrs == windows.INVALID_FILE_ATTRIBUTES {
		return false, nil
	}
	return (attrs & windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0, nil
}

// AGPathsEqual compares two paths using host filesystem case semantics.
func AGPathsEqual(a, b string) bool {
	ca, okA := CanonicalizeAGPath(a)
	cb, okB := CanonicalizeAGPath(b)
	if okA && okB {
		return strings.EqualFold(ca, cb)
	}
	return strings.EqualFold(filepath.Clean(strings.TrimSpace(a)), filepath.Clean(strings.TrimSpace(b)))
}

// AGPathKey returns a normalized deduplication/hash key for a canonical path.
func AGPathKey(canonicalPath string) string {
	return strings.ToLower(canonicalPath)
}
