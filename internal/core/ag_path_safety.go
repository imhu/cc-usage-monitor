package core

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// CanonicalizeAGPath cleans an absolute path and strips trailing separators (preserving volume root).
func CanonicalizeAGPath(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !filepath.IsAbs(trimmed) {
		return "", false
	}
	cleaned := filepath.Clean(trimmed)
	vol := filepath.VolumeName(cleaned)
	root := vol + string(filepath.Separator)
	if len(cleaned) > len(root) {
		cleaned = strings.TrimRight(cleaned, `/\`)
	}
	return cleaned, cleaned != ""
}

// IsSymlinkOrReparsePoint checks os.Lstat plus Windows reparse-point attributes (junctions, symlinks).
func IsSymlinkOrReparsePoint(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return true, nil
	}
	rp, rpErr := isReparsePointOS(path)
	if rpErr != nil {
		if errors.Is(rpErr, os.ErrNotExist) {
			return false, rpErr
		}
		return false, nil
	}
	return rp, nil
}

func pathAncestorSegments(absClean string) []string {
	vol := filepath.VolumeName(absClean)
	rest := strings.TrimPrefix(absClean, vol)
	rest = strings.TrimLeft(rest, `/\`)
	if rest == "" {
		return nil
	}
	parts := strings.FieldsFunc(rest, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	cur := vol + string(filepath.Separator)
	if vol == "" && strings.HasPrefix(absClean, "/") {
		cur = "/"
	}
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		cur = filepath.Join(cur, p)
		out = append(out, cur)
	}
	return out
}

// IsPathSymlinkFree verifies every existing segment along path exists and has no symlinks or reparse points.
func IsPathSymlinkFree(path string) bool {
	canon, ok := CanonicalizeAGPath(path)
	if !ok {
		return false
	}
	segs := pathAncestorSegments(canon)
	if len(segs) == 0 {
		info, err := os.Lstat(canon)
		return err == nil && info.IsDir()
	}
	for _, seg := range segs {
		isSym, err := IsSymlinkOrReparsePoint(seg)
		if err != nil || isSym {
			return false
		}
	}
	return true
}

// IsDirSymlinkFreeAllowingMissing verifies existing ancestor segments are regular directories with
// zero symlinks/reparse points, while allowing trailing directories to not exist yet (ENOENT).
func IsDirSymlinkFreeAllowingMissing(path string) bool {
	canon, ok := CanonicalizeAGPath(path)
	if !ok {
		return false
	}
	segs := pathAncestorSegments(canon)
	for _, seg := range segs {
		info, err := os.Lstat(seg)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return true
			}
			return false
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return false
		}
		if rp, rpErr := isReparsePointOS(seg); rpErr == nil && rp {
			return false
		}
	}
	return true
}

// EnsureDirSymlinkFree creates directory path component-by-component, rejecting any symlink/reparse point.
func EnsureDirSymlinkFree(path string, perm os.FileMode) error {
	canon, ok := CanonicalizeAGPath(path)
	if !ok {
		return fmt.Errorf("non-absolute directory %q", path)
	}
	segs := pathAncestorSegments(canon)
	for _, seg := range segs {
		info, err := os.Lstat(seg)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if mkErr := os.Mkdir(seg, perm); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
					return mkErr
				}
				continue
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("unsafe path segment %q", seg)
		}
		if rp, rpErr := isReparsePointOS(seg); rpErr == nil && rp {
			return fmt.Errorf("reparse point segment %q", seg)
		}
	}
	return nil
}

// IsRegularFileSymlinkFree verifies path exists as a regular file with no symlink/reparse point in its chain.
func IsRegularFileSymlinkFree(path string) bool {
	if !IsPathSymlinkFree(path) {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

// IsRegularDirSymlinkFree verifies path exists as a directory with no symlink/reparse point in its chain.
func IsRegularDirSymlinkFree(path string) bool {
	if !IsPathSymlinkFree(path) {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}

// AGDatabaseFileSignature returns a composite signature across <db>, -wal, -shm, and -journal,
// returning ("", false) if the main DB is missing or any component is a symlink or non-regular file.
func AGDatabaseFileSignature(dbPath string) (string, bool) {
	canon, ok := CanonicalizeAGPath(dbPath)
	if !ok {
		return "", false
	}
	parent := filepath.Dir(canon)
	if !IsRegularDirSymlinkFree(parent) {
		return "", false
	}
	fileSig := func(p string, required bool) (string, bool) {
		info, err := os.Lstat(p)
		if err != nil {
			if !required && errors.Is(err, os.ErrNotExist) {
				return "-", true
			}
			return "", false
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return "", false
		}
		if rp, rpErr := isReparsePointOS(p); rpErr == nil && rp {
			return "", false
		}
		return fmt.Sprintf("%d:%d", info.Size(), info.ModTime().UnixNano()), true
	}

	sMain, ok := fileSig(canon, true)
	if !ok {
		return "", false
	}
	sWal, ok := fileSig(canon+"-wal", false)
	if !ok {
		return "", false
	}
	sShm, ok := fileSig(canon+"-shm", false)
	if !ok {
		return "", false
	}
	sJrn, ok := fileSig(canon+"-journal", false)
	if !ok {
		return "", false
	}
	return sMain + "|" + sWal + "|" + sShm + "|" + sJrn, true
}
