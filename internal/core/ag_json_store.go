package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type AGJSONLoadStatus int

const (
	AGJSONEmpty AGJSONLoadStatus = iota
	AGJSONLoaded
	AGJSONFutureVersion
	AGJSONUnreadable
)

// LoadAGVersionedJSON loads a versioned JSON store with strict symlink protection,
// futureVersion read-only guarding, and corrupt-file backup recovery.
func LoadAGVersionedJSON[T any](filePath string, supportedVersion int, now time.Time) (T, AGJSONLoadStatus) {
	var zero T
	if strings.TrimSpace(filePath) == "" {
		return zero, AGJSONEmpty
	}
	canon, ok := CanonicalizeAGPath(filePath)
	if !ok {
		return zero, AGJSONUnreadable
	}
	parent := filepath.Dir(canon)
	if _, err := os.Lstat(parent); errors.Is(err, os.ErrNotExist) {
		if !IsDirSymlinkFreeAllowingMissing(parent) {
			return zero, AGJSONUnreadable
		}
		return zero, AGJSONEmpty
	}
	if !IsRegularDirSymlinkFree(parent) {
		return zero, AGJSONUnreadable
	}

	info, err := os.Lstat(canon)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return zero, AGJSONEmpty
		}
		return zero, AGJSONUnreadable
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return zero, AGJSONUnreadable
	}
	if rp, rpErr := isReparsePointOS(canon); rpErr == nil && rp {
		return zero, AGJSONUnreadable
	}

	raw, err := os.ReadFile(canon)
	if err != nil {
		return zero, AGJSONUnreadable
	}

	var probe versionProbe
	probeErr := json.Unmarshal(raw, &probe)
	if probeErr == nil && probe.Version > supportedVersion {
		return zero, AGJSONFutureVersion
	}

	var payload T
	if err := json.Unmarshal(raw, &payload); err == nil && probeErr == nil && probe.Version == supportedVersion {
		return payload, AGJSONLoaded
	}

	backupCorruptJSONFile(canon, now)
	return zero, AGJSONEmpty
}

func backupCorruptJSONFile(filePath string, now time.Time) {
	baseBackup := fmt.Sprintf("%s.corrupt-%d.bak", filePath, now.Unix())
	if _, err := os.Lstat(baseBackup); errors.Is(err, os.ErrNotExist) {
		_ = os.Rename(filePath, baseBackup)
		return
	}
	altBackup := fmt.Sprintf("%s.corrupt-%d-%d.bak", filePath, now.Unix(), now.Nanosecond()%1_000_000)
	_ = os.Rename(filePath, altBackup)
}

// SaveAGVersionedJSON atomically persists raw bytes to filePath with symlink/reparse checks.
func SaveAGVersionedJSON(filePath string, data []byte) error {
	if strings.TrimSpace(filePath) == "" {
		return nil
	}
	canon, ok := CanonicalizeAGPath(filePath)
	if !ok {
		return fmt.Errorf("non-absolute path %q", filePath)
	}
	parent := filepath.Dir(canon)
	if err := EnsureDirSymlinkFree(parent, 0o700); err != nil {
		return err
	}
	if isSym, err := IsSymlinkOrReparsePoint(canon); err == nil && isSym {
		return errors.New("refusing to write symlink target")
	}

	f, err := os.CreateTemp(parent, "."+filepath.Base(canon)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	_ = f.Sync()
	if err := f.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)

	if isSym, err := IsSymlinkOrReparsePoint(canon); err == nil && isSym {
		return errors.New("target became symlink before rename")
	}
	var renameErr error
	for attempt := 0; attempt < 5; attempt++ {
		if renameErr = os.Rename(tmp, canon); renameErr == nil {
			cleanup = false
			return nil
		}
		time.Sleep(time.Duration(attempt+1) * 20 * time.Millisecond)
	}
	return renameErr
}
