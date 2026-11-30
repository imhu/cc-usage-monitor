package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// AGCompactLedgerEntry is a privacy-safe numeric-only entry persisted inside usage-monitor-ledger-v1.json.
// Never stores prompts, replies, file paths, or credentials.
type AGCompactLedgerEntry struct {
	T float64 `json:"t"` // Epoch seconds (millisecond precision)
	M string  `json:"m"` // Model identifier
	I int64   `json:"i"` // Uncached input tokens
	C int64   `json:"c"` // Cache read tokens
	O int64   `json:"o"` // Output tokens
}

func newAGCompactEntry(rec AGTranscriptRecord) AGCompactLedgerEntry {
	ms := math.Round(float64(rec.Timestamp.UnixNano()) / 1e6)
	return AGCompactLedgerEntry{
		T: ms / 1000.0,
		M: rec.Model,
		I: rec.InputTokens,
		C: rec.CacheReadTokens,
		O: rec.OutputTokens,
	}
}

func (e AGCompactLedgerEntry) toRecord(convID string) AGTranscriptRecord {
	sec, frac := math.Modf(e.T)
	ns := int64(math.Round(frac * 1e9))
	if ns >= 1e9 {
		sec++
		ns -= 1e9
	}
	return AGTranscriptRecord{
		Timestamp:       time.Unix(int64(sec), ns).UTC(),
		Model:           e.M,
		InputTokens:     e.I,
		CacheReadTokens: e.C,
		OutputTokens:    e.O,
		ConversationID:  convID,
	}
}

type agLedgerFile struct {
	Version       int                               `json:"version"`
	UpdatedAt     time.Time                         `json:"updatedAt"`
	Conversations map[string][]AGCompactLedgerEntry `json:"conversations"`
}

type versionProbe struct {
	Version int `json:"version"`
}

// AGUsageLedger incrementally persists per-conversation numeric token & timestamp stats
// so deleting historical Antigravity brain conversations never erases cumulative spend.
type AGUsageLedger struct {
	fileURL               string
	mu                    sync.Mutex
	conversations         map[string][]AGCompactLedgerEntry
	cachedRecords         []AGTranscriptRecord
	loaded                bool
	readOnlyFutureVersion bool
	hasUnflushedChanges   bool
	lastFlushAt           time.Time
}

func NewAGUsageLedger(filePath string) *AGUsageLedger {
	return &AGUsageLedger{
		fileURL:       filePath,
		conversations: map[string][]AGCompactLedgerEntry{},
	}
}

func compactEntriesEqual(a, b []AGCompactLedgerEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// MergeAndPersist merges live scanned records (keyed by conversation ID) with archived conversations.
// Any conversation deleted from disk retains its previously persisted numeric entries.
func (l *AGUsageLedger) MergeAndPersist(liveByConv map[string][]AGTranscriptRecord, now time.Time, forceFlush bool) ([]AGTranscriptRecord, int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	canPersist := l.loadIfNeededLocked(now)
	mutated := false

	for convID, liveRecs := range liveByConv {
		if len(liveRecs) == 0 {
			continue
		}
		compact := make([]AGCompactLedgerEntry, len(liveRecs))
		for i, r := range liveRecs {
			compact[i] = newAGCompactEntry(r)
		}
		if prev, exists := l.conversations[convID]; !exists || !compactEntriesEqual(prev, compact) {
			l.conversations[convID] = compact
			l.hasUnflushedChanges = true
			mutated = true
		}
	}

	if mutated || (len(l.cachedRecords) == 0 && len(l.conversations) > 0) {
		l.rebuildRecordCacheLocked()
	}

	if canPersist && !l.readOnlyFutureVersion && l.hasUnflushedChanges {
		if forceFlush || l.lastFlushAt.IsZero() || now.Sub(l.lastFlushAt) >= 2*time.Second {
			l.saveLocked(now)
		}
	}

	out := make([]AGTranscriptRecord, len(l.cachedRecords))
	copy(out, l.cachedRecords)
	return out, len(l.conversations)
}

func (l *AGUsageLedger) Flush(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.loaded || l.readOnlyFutureVersion || !l.hasUnflushedChanges {
		return
	}
	l.saveLocked(now)
}

func (l *AGUsageLedger) rebuildRecordCacheLocked() {
	keys := make([]string, 0, len(l.conversations))
	total := 0
	for k, v := range l.conversations {
		keys = append(keys, k)
		total += len(v)
	}
	sort.Strings(keys)
	recs := make([]AGTranscriptRecord, 0, total)
	for _, convID := range keys {
		for _, e := range l.conversations[convID] {
			recs = append(recs, e.toRecord(convID))
		}
	}
	l.cachedRecords = recs
}

func (l *AGUsageLedger) loadIfNeededLocked(now time.Time) bool {
	if l.loaded {
		return !l.readOnlyFutureVersion
	}
	if strings.TrimSpace(l.fileURL) == "" {
		l.loaded = true
		return false
	}

	info, err := os.Lstat(l.fileURL)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			l.loaded = true
			return true
		}
		return false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false
	}

	data, err := os.ReadFile(l.fileURL)
	if err != nil {
		return false
	}

	var decoded agLedgerFile
	if err := json.Unmarshal(data, &decoded); err == nil && decoded.Version > 0 {
		if decoded.Version == 1 {
			if decoded.Conversations != nil {
				l.conversations = decoded.Conversations
			}
			l.loaded = true
			l.rebuildRecordCacheLocked()
			return true
		}
		if decoded.Version > 1 {
			l.readOnlyFutureVersion = true
			l.loaded = true
			return false
		}
	} else {
		var probe versionProbe
		if err := json.Unmarshal(data, &probe); err == nil && probe.Version > 1 {
			l.readOnlyFutureVersion = true
			l.loaded = true
			return false
		}
	}

	backup := fmt.Sprintf("%s.corrupt-%d.bak", l.fileURL, now.Unix())
	_ = os.Rename(l.fileURL, backup)
	l.loaded = true
	return true
}

func (l *AGUsageLedger) saveLocked(now time.Time) {
	if strings.TrimSpace(l.fileURL) == "" {
		return
	}
	payload := agLedgerFile{
		Version:       1,
		UpdatedAt:     now.UTC(),
		Conversations: l.conversations,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	if err := writeAtomicCoreFile(l.fileURL, data, 0o600); err == nil {
		l.lastFlushAt = now
		l.hasUnflushedChanges = false
	}
}

func writeAtomicCoreFile(path string, data []byte, perm os.FileMode) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return errors.New("refusing to write symlink target")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".ccmonitor-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	_ = f.Sync()
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(tmp, perm)
	var renameErr error
	for attempt := 0; attempt < 5; attempt++ {
		if renameErr = os.Rename(tmp, path); renameErr == nil {
			return nil
		}
		time.Sleep(time.Duration(attempt+1) * 20 * time.Millisecond)
	}
	_ = os.Remove(tmp)
	return renameErr
}
