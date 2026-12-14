package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type AGExternalSourceStatus string

const (
	AGExtStatusPending  AGExternalSourceStatus = "pending"
	AGExtStatusEnabled  AGExternalSourceStatus = "enabled"
	AGExtStatusDisabled AGExternalSourceStatus = "disabled"
)

type AGExternalSourceOrigin string

const (
	AGExtOriginDiscovered AGExternalSourceOrigin = "discovered"
	AGExtOriginManual     AGExternalSourceOrigin = "manual"
)

type AGExternalSourceEntry struct {
	ID                        string                 `json:"id"`
	Label                     string                 `json:"label"`
	RootPath                  string                 `json:"rootPath"`
	Status                    AGExternalSourceStatus `json:"status"`
	Origin                    AGExternalSourceOrigin `json:"origin"`
	DiscoveredBy              string                 `json:"discoveredBy,omitempty"`
	IncludeInQuotaCalibration bool                   `json:"includeInQuotaCalibration"`
	CreatedAt                 time.Time              `json:"createdAt"`
	UpdatedAt                 time.Time              `json:"updatedAt"`
}

func (e AGExternalSourceEntry) BrainDir() string {
	return filepath.Join(e.RootPath, "brain")
}

func (e AGExternalSourceEntry) ConversationsDir() string {
	return filepath.Join(e.RootPath, "conversations")
}

func (e AGExternalSourceEntry) SummaryDBPath() string {
	return filepath.Join(e.RootPath, "conversation_summaries.db")
}

// MakeAGExternalSourceID generates deterministic "ext-<16 hex chars>" from a canonical path.
func MakeAGExternalSourceID(canonicalRootPath string) string {
	sum := sha256.Sum256([]byte(AGPathKey(canonicalRootPath)))
	return "ext-" + hex.EncodeToString(sum[:8])
}

// SanitizeAGSourceLabel collapses newlines, trims whitespace, caps length to 40 runes, and falls back safely.
func SanitizeAGSourceLabel(raw, rootPath string) string {
	cleaned := strings.ReplaceAll(raw, "\r", " ")
	cleaned = strings.ReplaceAll(cleaned, "\n", " ")
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	if cleaned == "" {
		base := strings.TrimSpace(filepath.Base(rootPath))
		if base != "" && base != "." && base != string(filepath.Separator) {
			cleaned = base
		} else {
			cleaned = "External"
		}
	}
	runes := []rune(cleaned)
	if len(runes) > 40 {
		cleaned = strings.TrimSpace(string(runes[:40]))
	}
	if cleaned == "" {
		return "External"
	}
	return cleaned
}

var agGenericSourceFolderNames = map[string]bool{
	"antigravity-acp": true,
	"antigravity-cli": true,
	"antigravity":     true,
	"data":            true,
	".gemini":         true,
}

// InferAGSourceLabelAndDiscoverer derives a friendly label and discoverer tag from a data root path.
func InferAGSourceLabelAndDiscoverer(rootPath string) (label, discoveredBy string) {
	slashed := "/" + strings.ToLower(filepath.ToSlash(filepath.Clean(rootPath))) + "/"
	if strings.Contains(slashed, "/.t3/") || strings.Contains(slashed, "/t3code/") {
		return "T3 Code", "t3code"
	}
	if strings.Contains(slashed, "/.paseo/") {
		return "Paseo", "paseo"
	}
	leaf := strings.TrimSpace(filepath.Base(rootPath))
	if leaf != "" && !agGenericSourceFolderNames[strings.ToLower(leaf)] {
		return SanitizeAGSourceLabel(leaf, rootPath), "agy-process"
	}
	parent := strings.TrimSpace(filepath.Base(filepath.Dir(rootPath)))
	if parent != "" && parent != "." && parent != string(filepath.Separator) && !agGenericSourceFolderNames[strings.ToLower(parent)] {
		return SanitizeAGSourceLabel(parent, rootPath), "agy-process"
	}
	return "agy ACP", "agy-process"
}

type AGDiscoveredExternalSource struct {
	RootPath            string
	Label               string
	DiscoveredBy        string
	TranscriptCount     int
	HasConversationsDir bool
	HasSummaryDB        bool
}

func isExcludedDefaultAGRoot(canon string, excludedDefaults []string) bool {
	for _, ex := range excludedDefaults {
		if strings.TrimSpace(ex) == "" {
			continue
		}
		if AGPathsEqual(canon, ex) {
			return true
		}
	}
	return false
}

// ParseAGAgyArguments parses `agy` process argv for isolated `--gemini-dir` / `--app-data-dir`
// data directories, returning nil for default CLI sessions or invalid empty flags.
func ParseAGAgyArguments(argv []string, homeDir string, excludedDefaults []string) *AGDiscoveredExternalSource {
	if len(argv) <= 1 {
		return nil
	}
	var geminiDirRaw, appDataDirRaw *string
	hasInvalidEmptyFlag := false

	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" {
			break
		}
		var flagName, val string
		hasVal := false
		if eq := strings.IndexByte(arg, '='); eq > 0 {
			flagName = arg[:eq]
			val = arg[eq+1:]
			hasVal = true
		} else {
			flagName = arg
		}

		switch flagName {
		case "--gemini-dir", "--gemini_dir":
			if !hasVal {
				if i+1 >= len(argv) || argv[i+1] == "--" {
					hasInvalidEmptyFlag = true
					continue
				}
				i++
				val = argv[i]
			}
			trimmed := strings.TrimSpace(val)
			if trimmed == "" {
				hasInvalidEmptyFlag = true
				continue
			}
			v := trimmed
			geminiDirRaw = &v

		case "--app-data-dir", "--app_data_dir":
			if !hasVal {
				if i+1 >= len(argv) || argv[i+1] == "--" {
					hasInvalidEmptyFlag = true
					continue
				}
				i++
				val = argv[i]
			}
			trimmed := strings.TrimSpace(val)
			if trimmed == "" {
				hasInvalidEmptyFlag = true
				continue
			}
			v := trimmed
			appDataDirRaw = &v
		}
	}

	if hasInvalidEmptyFlag || (geminiDirRaw == nil && appDataDirRaw == nil) {
		return nil
	}

	effectiveGemini := ".gemini"
	if geminiDirRaw != nil {
		effectiveGemini = *geminiDirRaw
	}
	var resolvedGemini string
	if filepath.IsAbs(effectiveGemini) {
		resolvedGemini = filepath.Clean(effectiveGemini)
	} else {
		resolvedGemini = filepath.Join(homeDir, effectiveGemini)
	}

	effectiveAppData := "antigravity-cli"
	if appDataDirRaw != nil {
		effectiveAppData = *appDataDirRaw
	}
	trimmedAppData := strings.TrimLeft(effectiveAppData, `/\`)
	resolvedRoot := resolvedGemini
	if trimmedAppData != "" {
		resolvedRoot = filepath.Join(resolvedGemini, trimmedAppData)
	}

	canon, ok := CanonicalizeAGPath(resolvedRoot)
	if !ok {
		return nil
	}
	if isExcludedDefaultAGRoot(canon, excludedDefaults) {
		return nil
	}
	label, discBy := InferAGSourceLabelAndDiscoverer(canon)
	return &AGDiscoveredExternalSource{
		RootPath:     canon,
		Label:        label,
		DiscoveredBy: discBy,
	}
}

func countAGValidTranscripts(brainDir string) int {
	entries, err := os.ReadDir(brainDir)
	if err != nil {
		return 0
	}
	count := 0
	for _, ent := range entries {
		name := ent.Name()
		if strings.HasPrefix(name, ".") || !ent.IsDir() {
			continue
		}
		convDir := filepath.Join(brainDir, name)
		if isSym, err := IsSymlinkOrReparsePoint(convDir); err != nil || isSym {
			continue
		}
		trPath := filepath.Join(convDir, ".system_generated", "logs", "transcript.jsonl")
		if IsRegularFileSymlinkFree(trPath) {
			count++
		}
	}
	return count
}

// EvaluateAGDataRoot validates whether rootPath is a symlink-free Antigravity data directory
// (containing `brain/` plus at least one of transcripts, `conversations/`, or `conversation_summaries.db`).
func EvaluateAGDataRoot(rootPath string, excludedDefaults []string) (*AGDiscoveredExternalSource, bool) {
	canon, ok := CanonicalizeAGPath(rootPath)
	if !ok || isExcludedDefaultAGRoot(canon, excludedDefaults) {
		return nil, false
	}
	if !IsRegularDirSymlinkFree(canon) {
		return nil, false
	}
	brainDir := filepath.Join(canon, "brain")
	if !IsRegularDirSymlinkFree(brainDir) {
		return nil, false
	}
	hasConvs := IsRegularDirSymlinkFree(filepath.Join(canon, "conversations"))
	hasSummaryDB := IsRegularFileSymlinkFree(filepath.Join(canon, "conversation_summaries.db"))
	trCount := countAGValidTranscripts(brainDir)
	if trCount == 0 && !hasConvs && !hasSummaryDB {
		return nil, false
	}
	label, discBy := InferAGSourceLabelAndDiscoverer(canon)
	return &AGDiscoveredExternalSource{
		RootPath:            canon,
		Label:               label,
		DiscoveredBy:        discBy,
		TranscriptCount:     trCount,
		HasConversationsDir: hasConvs,
		HasSummaryDB:        hasSummaryDB,
	}, true
}

// DiscoverKnownAGSources scans known third-party isolated data roots (such as T3 Code).
func DiscoverKnownAGSources(homeDir string, excludedDefaults []string) []AGDiscoveredExternalSource {
	if strings.TrimSpace(homeDir) == "" {
		return nil
	}
	t3Base := filepath.Join(homeDir, ".t3", "userdata", "providers", "antigravity")
	if !IsRegularDirSymlinkFree(t3Base) {
		return nil
	}
	entries, err := os.ReadDir(t3Base)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, ent := range entries {
		if !strings.HasPrefix(ent.Name(), ".") && ent.IsDir() {
			names = append(names, ent.Name())
		}
	}
	sort.Strings(names)

	var out []AGDiscoveredExternalSource
	for _, name := range names {
		hashDir := filepath.Join(t3Base, name)
		if isSym, err := IsSymlinkOrReparsePoint(hashDir); err != nil || isSym {
			continue
		}
		acpDir := filepath.Join(hashDir, "antigravity-acp")
		if cand, ok := EvaluateAGDataRoot(acpDir, excludedDefaults); ok {
			cand.Label = "T3 Code"
			cand.DiscoveredBy = "t3code"
			out = append(out, *cand)
		}
	}
	return out
}

type AGDirectoryInspectionKind int

const (
	AGInspectFoundWithData AGDirectoryInspectionKind = iota
	AGInspectFoundEmptyStructure
	AGInspectScanLimitReached
	AGInspectNotDataDirectory
	AGInspectSymlinkRejected
)

type AGDirectoryInspectionResult struct {
	Kind         AGDirectoryInspectionKind
	Candidates   []AGDiscoveredExternalSource
	HitLimit     bool
	VisitedCount int
	MaxDepth     int
}

const (
	agInspectDefaultMaxDepth   = 4
	agInspectDefaultMaxVisited = 300
)

var agInspectSkippedDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	".trash":       true,
	"caches":       true,
	".build":       true,
	"deriveddata":  true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
}

// InspectAGDirectory runs the bounded 5-state precheck for a manually selected directory,
// including `brain/` lifting, symlink rejection, and BFS discovery up to depth 4 / 300 dirs.
func InspectAGDirectory(rawPath string, excludedDefaults []string) AGDirectoryInspectionResult {
	return inspectAGDirectoryBounded(rawPath, excludedDefaults, agInspectDefaultMaxDepth, agInspectDefaultMaxVisited)
}

func inspectAGDirectoryBounded(rawPath string, excludedDefaults []string, maxDepth, maxVisited int) AGDirectoryInspectionResult {
	canon, ok := CanonicalizeAGPath(rawPath)
	if !ok {
		return AGDirectoryInspectionResult{Kind: AGInspectNotDataDirectory, MaxDepth: maxDepth}
	}
	if _, err := os.Lstat(canon); errors.Is(err, os.ErrNotExist) {
		return AGDirectoryInspectionResult{Kind: AGInspectNotDataDirectory, MaxDepth: maxDepth}
	}
	if !IsRegularDirSymlinkFree(canon) {
		return AGDirectoryInspectionResult{Kind: AGInspectSymlinkRejected, MaxDepth: maxDepth}
	}

	// Step 2: `brain` lift -> check parent directory first.
	if strings.EqualFold(filepath.Base(canon), "brain") {
		parent := filepath.Dir(canon)
		if cand, valid := EvaluateAGDataRoot(parent, excludedDefaults); valid {
			kind := AGInspectFoundEmptyStructure
			if cand.TranscriptCount > 0 {
				kind = AGInspectFoundWithData
			}
			return AGDirectoryInspectionResult{
				Kind:       kind,
				Candidates: []AGDiscoveredExternalSource{*cand},
				MaxDepth:   maxDepth,
			}
		}
	}

	// Step 3: Depth-0 direct match.
	if cand, valid := EvaluateAGDataRoot(canon, excludedDefaults); valid {
		kind := AGInspectFoundEmptyStructure
		if cand.TranscriptCount > 0 {
			kind = AGInspectFoundWithData
		}
		return AGDirectoryInspectionResult{
			Kind:       kind,
			Candidates: []AGDiscoveredExternalSource{*cand},
			MaxDepth:   maxDepth,
		}
	}

	// Step 4: Bounded BFS.
	type bfsNode struct {
		path  string
		depth int
	}
	listChildDirs := func(dir string) []string {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil
		}
		names := make([]string, 0, len(entries))
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			if agInspectSkippedDirs[strings.ToLower(ent.Name())] {
				continue
			}
			names = append(names, ent.Name())
		}
		sort.Strings(names)
		out := make([]string, 0, len(names))
		for _, nm := range names {
			sub := filepath.Join(dir, nm)
			if isSym, err := IsSymlinkOrReparsePoint(sub); err != nil || isSym {
				continue
			}
			out = append(out, sub)
		}
		return out
	}

	var queue []bfsNode
	hitLimit := false
	if maxDepth < 1 {
		hitLimit = true
	} else {
		for _, sub := range listChildDirs(canon) {
			queue = append(queue, bfsNode{path: sub, depth: 1})
		}
	}

	var candidates []AGDiscoveredExternalSource
	visited := 0
	for qIdx := 0; qIdx < len(queue); qIdx++ {
		if visited >= maxVisited {
			hitLimit = true
			break
		}
		node := queue[qIdx]
		visited++

		if cand, valid := EvaluateAGDataRoot(node.path, excludedDefaults); valid {
			candidates = append(candidates, *cand)
			continue
		}
		if node.depth >= maxDepth {
			if len(listChildDirs(node.path)) > 0 {
				hitLimit = true
			}
			continue
		}
		children := listChildDirs(node.path)
		for _, ch := range children {
			if visited+(len(queue)-qIdx) >= maxVisited {
				hitLimit = true
				break
			}
			queue = append(queue, bfsNode{path: ch, depth: node.depth + 1})
		}
	}

	if len(candidates) == 0 {
		if hitLimit {
			return AGDirectoryInspectionResult{
				Kind:         AGInspectScanLimitReached,
				HitLimit:     true,
				VisitedCount: visited,
				MaxDepth:     maxDepth,
			}
		}
		return AGDirectoryInspectionResult{
			Kind:         AGInspectNotDataDirectory,
			VisitedCount: visited,
			MaxDepth:     maxDepth,
		}
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].TranscriptCount != candidates[j].TranscriptCount {
			return candidates[i].TranscriptCount > candidates[j].TranscriptCount
		}
		return candidates[i].RootPath < candidates[j].RootPath
	})

	kind := AGInspectFoundEmptyStructure
	for _, c := range candidates {
		if c.TranscriptCount > 0 {
			kind = AGInspectFoundWithData
			break
		}
	}
	return AGDirectoryInspectionResult{
		Kind:         kind,
		Candidates:   candidates,
		HitLimit:     hitLimit,
		VisitedCount: visited,
		MaxDepth:     maxDepth,
	}
}

// --- External Source Store (`usage-monitor-sources-v1.json`) ---

type agExternalSourcesDiskFile struct {
	Version          int                     `json:"version"`
	UpdatedAt        time.Time               `json:"updatedAt"`
	Sources          []AGExternalSourceEntry `json:"sources"`
	IgnoredPaths     []string                `json:"ignoredPaths"`
	RetiredIDsByPath map[string]string       `json:"retiredIdsByPath,omitempty"`
}

type AGManualSourceAddOutcome int

const (
	AGManualSourceAdded AGManualSourceAddOutcome = iota
	AGManualSourceReactivated
	AGManualSourceRejected
)

type AGExternalSourceStore struct {
	filePath              string
	excludedDefaults      []string
	mu                    sync.Mutex
	ioMu                  sync.Mutex
	sources               []AGExternalSourceEntry
	ignoredPaths          []string
	retiredIDsByPath      map[string]string
	loaded                bool
	readOnlyFutureVersion bool
}

func NewAGExternalSourceStore(filePath string, excludedDefaults []string) *AGExternalSourceStore {
	ex := make([]string, len(excludedDefaults))
	copy(ex, excludedDefaults)
	return &AGExternalSourceStore{
		filePath:         filePath,
		excludedDefaults: ex,
		retiredIDsByPath: map[string]string{},
	}
}

func (s *AGExternalSourceStore) Snapshot() []AGExternalSourceEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.loadIfNeededLocked(time.Now())
	out := make([]AGExternalSourceEntry, len(s.sources))
	copy(out, s.sources)
	return out
}

func (s *AGExternalSourceStore) EnabledEntries() []AGExternalSourceEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.loadIfNeededLocked(time.Now())
	var out []AGExternalSourceEntry
	for _, e := range s.sources {
		if e.Status == AGExtStatusEnabled {
			out = append(out, e)
		}
	}
	return out
}

func (s *AGExternalSourceStore) IgnoredCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.loadIfNeededLocked(time.Now())
	return len(s.ignoredPaths)
}

func (s *AGExternalSourceStore) IsReadOnlyFutureVersion() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.loadIfNeededLocked(time.Now())
	return s.readOnlyFutureVersion
}

func (s *AGExternalSourceStore) validateStoredRoot(raw string) (string, bool) {
	canon, ok := CanonicalizeAGPath(raw)
	if !ok || isExcludedDefaultAGRoot(canon, s.excludedDefaults) {
		return "", false
	}
	if !IsDirSymlinkFreeAllowingMissing(canon) {
		return "", false
	}
	return canon, true
}

func (s *AGExternalSourceStore) validateCandidateRoot(raw string) (string, bool) {
	canon, ok := CanonicalizeAGPath(raw)
	if !ok || isExcludedDefaultAGRoot(canon, s.excludedDefaults) {
		return "", false
	}
	if !IsRegularDirSymlinkFree(canon) {
		return "", false
	}
	return canon, true
}

func (s *AGExternalSourceStore) loadIfNeededLocked(now time.Time) bool {
	if s.loaded {
		return !s.readOnlyFutureVersion
	}
	if strings.TrimSpace(s.filePath) == "" {
		s.loaded = true
		return false
	}
	disk, status := LoadAGVersionedJSON[agExternalSourcesDiskFile](s.filePath, 1, now)
	switch status {
	case AGJSONEmpty:
		s.loaded = true
		return true
	case AGJSONFutureVersion:
		s.readOnlyFutureVersion = true
		s.loaded = true
		return false
	case AGJSONUnreadable:
		return false
	case AGJSONLoaded:
		seenPaths := map[string]bool{}
		cleanSources := make([]AGExternalSourceEntry, 0, len(disk.Sources))
		didMigratePending := false
		for _, e := range disk.Sources {
			canon, ok := s.validateStoredRoot(e.RootPath)
			if !ok {
				continue
			}
			pk := AGPathKey(canon)
			if seenPaths[pk] {
				continue
			}
			seenPaths[pk] = true
			e.RootPath = canon
			if strings.TrimSpace(e.ID) == "" {
				e.ID = MakeAGExternalSourceID(canon)
			}
			e.Label = SanitizeAGSourceLabel(e.Label, canon)
			if e.Status == AGExtStatusPending || e.Status == "" {
				e.Status = AGExtStatusEnabled
				didMigratePending = true
			}
			if e.Origin == "" {
				e.Origin = AGExtOriginDiscovered
			}
			cleanSources = append(cleanSources, e)
		}

		seenIgn := map[string]bool{}
		cleanIgnored := make([]string, 0, len(disk.IgnoredPaths))
		for _, p := range disk.IgnoredPaths {
			canon, ok := CanonicalizeAGPath(p)
			if !ok {
				continue
			}
			pk := AGPathKey(canon)
			if !seenIgn[pk] {
				seenIgn[pk] = true
				cleanIgnored = append(cleanIgnored, canon)
			}
		}

		cleanRetired := map[string]string{}
		for p, id := range disk.RetiredIDsByPath {
			if canon, ok := CanonicalizeAGPath(p); ok && strings.TrimSpace(id) != "" {
				cleanRetired[canon] = strings.TrimSpace(id)
			}
		}

		s.sources = cleanSources
		s.ignoredPaths = cleanIgnored
		s.retiredIDsByPath = cleanRetired
		s.loaded = true

		if didMigratePending {
			_ = s.persistLocked(now)
		}
		return true
	}
	return false
}

func (s *AGExternalSourceStore) isIgnoredLocked(canon string) bool {
	for _, p := range s.ignoredPaths {
		if AGPathsEqual(p, canon) {
			return true
		}
	}
	return false
}

func (s *AGExternalSourceStore) removeIgnoredLocked(canon string) {
	kept := s.ignoredPaths[:0]
	for _, p := range s.ignoredPaths {
		if !AGPathsEqual(p, canon) {
			kept = append(kept, p)
		}
	}
	s.ignoredPaths = kept
}

func (s *AGExternalSourceStore) popRetiredIDLocked(canon string) string {
	for p, id := range s.retiredIDsByPath {
		if AGPathsEqual(p, canon) {
			delete(s.retiredIDsByPath, p)
			return id
		}
	}
	return ""
}

func (s *AGExternalSourceStore) persistLocked(now time.Time) error {
	if strings.TrimSpace(s.filePath) == "" {
		return nil
	}
	s.ioMu.Lock()
	defer s.ioMu.Unlock()

	payload := agExternalSourcesDiskFile{
		Version:      1,
		UpdatedAt:    now.UTC(),
		Sources:      s.sources,
		IgnoredPaths: s.ignoredPaths,
	}
	if payload.Sources == nil {
		payload.Sources = []AGExternalSourceEntry{}
	}
	if payload.IgnoredPaths == nil {
		payload.IgnoredPaths = []string{}
	}
	if len(s.retiredIDsByPath) > 0 {
		payload.RetiredIDsByPath = maps.Clone(s.retiredIDsByPath)
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return SaveAGVersionedJSON(s.filePath, data)
}

func (s *AGExternalSourceStore) cloneStateLocked() ([]AGExternalSourceEntry, []string, map[string]string) {
	sc := make([]AGExternalSourceEntry, len(s.sources))
	copy(sc, s.sources)
	ic := make([]string, len(s.ignoredPaths))
	copy(ic, s.ignoredPaths)
	rc := maps.Clone(s.retiredIDsByPath)
	if rc == nil {
		rc = map[string]string{}
	}
	return sc, ic, rc
}

// RegisterDiscovered silently registers a newly discovered external data root as enabled (calibration=false).
// Returns the added entry, or nil if ignored, already registered, invalid, or read-only.
func (s *AGExternalSourceStore) RegisterDiscovered(rootPath, label, discoveredBy string, now time.Time) *AGExternalSourceEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loadIfNeededLocked(now) || s.readOnlyFutureVersion {
		return nil
	}
	canon, ok := s.validateCandidateRoot(rootPath)
	if !ok || s.isIgnoredLocked(canon) {
		return nil
	}
	for _, e := range s.sources {
		if AGPathsEqual(e.RootPath, canon) {
			return nil
		}
	}

	prevSources, prevIgnored, prevRetired := s.cloneStateLocked()
	id := s.popRetiredIDLocked(canon)
	if id == "" {
		id = MakeAGExternalSourceID(canon)
	}
	entry := AGExternalSourceEntry{
		ID:                        id,
		Label:                     SanitizeAGSourceLabel(label, canon),
		RootPath:                  canon,
		Status:                    AGExtStatusEnabled,
		Origin:                    AGExtOriginDiscovered,
		DiscoveredBy:              strings.TrimSpace(discoveredBy),
		IncludeInQuotaCalibration: false,
		CreatedAt:                 now.UTC(),
		UpdatedAt:                 now.UTC(),
	}
	s.sources = append(s.sources, entry)
	if err := s.persistLocked(now); err != nil {
		s.sources, s.ignoredPaths, s.retiredIDsByPath = prevSources, prevIgnored, prevRetired
		return nil
	}
	return &entry
}

// AddOrUpdateManual adds a manual external data source or reactivates an existing/previously ignored one.
func (s *AGExternalSourceStore) AddOrUpdateManual(rootPath, label string, includeInCal bool, now time.Time) (AGManualSourceAddOutcome, *AGExternalSourceEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loadIfNeededLocked(now) {
		if s.readOnlyFutureVersion {
			return AGManualSourceRejected, nil, errors.New("sources file uses a newer schema version (read-only)")
		}
		return AGManualSourceRejected, nil, errors.New("sources file is unreadable")
	}
	canon, ok := s.validateCandidateRoot(rootPath)
	if !ok {
		return AGManualSourceRejected, nil, errors.New("invalid, default, or symlinked data directory")
	}

	prevSources, prevIgnored, prevRetired := s.cloneStateLocked()
	s.removeIgnoredLocked(canon)
	cleanLabel := SanitizeAGSourceLabel(label, canon)

	for i := range s.sources {
		if AGPathsEqual(s.sources[i].RootPath, canon) {
			s.sources[i].Status = AGExtStatusEnabled
			s.sources[i].Label = cleanLabel
			s.sources[i].IncludeInQuotaCalibration = includeInCal
			s.sources[i].UpdatedAt = now.UTC()
			if err := s.persistLocked(now); err != nil {
				s.sources, s.ignoredPaths, s.retiredIDsByPath = prevSources, prevIgnored, prevRetired
				return AGManualSourceRejected, nil, err
			}
			cp := s.sources[i]
			return AGManualSourceReactivated, &cp, nil
		}
	}

	id := s.popRetiredIDLocked(canon)
	if id == "" {
		id = MakeAGExternalSourceID(canon)
	}
	entry := AGExternalSourceEntry{
		ID:                        id,
		Label:                     cleanLabel,
		RootPath:                  canon,
		Status:                    AGExtStatusEnabled,
		Origin:                    AGExtOriginManual,
		IncludeInQuotaCalibration: includeInCal,
		CreatedAt:                 now.UTC(),
		UpdatedAt:                 now.UTC(),
	}
	s.sources = append(s.sources, entry)
	if err := s.persistLocked(now); err != nil {
		s.sources, s.ignoredPaths, s.retiredIDsByPath = prevSources, prevIgnored, prevRetired
		return AGManualSourceRejected, nil, err
	}
	return AGManualSourceAdded, &entry, nil
}

func (s *AGExternalSourceStore) SetEnabled(id string, enabled bool, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loadIfNeededLocked(now) || s.readOnlyFutureVersion {
		return false
	}
	want := AGExtStatusDisabled
	if enabled {
		want = AGExtStatusEnabled
	}
	prevSources, prevIgnored, prevRetired := s.cloneStateLocked()
	for i := range s.sources {
		if s.sources[i].ID == id {
			if s.sources[i].Status == want {
				return false
			}
			s.sources[i].Status = want
			s.sources[i].UpdatedAt = now.UTC()
			if err := s.persistLocked(now); err != nil {
				s.sources, s.ignoredPaths, s.retiredIDsByPath = prevSources, prevIgnored, prevRetired
				return false
			}
			return true
		}
	}
	return false
}

func (s *AGExternalSourceStore) Rename(id, newLabel string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loadIfNeededLocked(now) || s.readOnlyFutureVersion {
		return false
	}
	prevSources, prevIgnored, prevRetired := s.cloneStateLocked()
	for i := range s.sources {
		if s.sources[i].ID == id {
			clean := SanitizeAGSourceLabel(newLabel, s.sources[i].RootPath)
			if s.sources[i].Label == clean {
				return false
			}
			s.sources[i].Label = clean
			s.sources[i].UpdatedAt = now.UTC()
			if err := s.persistLocked(now); err != nil {
				s.sources, s.ignoredPaths, s.retiredIDsByPath = prevSources, prevIgnored, prevRetired
				return false
			}
			return true
		}
	}
	return false
}

func (s *AGExternalSourceStore) SetIncludeInCalibration(id string, include bool, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loadIfNeededLocked(now) || s.readOnlyFutureVersion {
		return false
	}
	prevSources, prevIgnored, prevRetired := s.cloneStateLocked()
	for i := range s.sources {
		if s.sources[i].ID == id {
			if s.sources[i].IncludeInQuotaCalibration == include {
				return false
			}
			s.sources[i].IncludeInQuotaCalibration = include
			s.sources[i].UpdatedAt = now.UTC()
			if err := s.persistLocked(now); err != nil {
				s.sources, s.ignoredPaths, s.retiredIDsByPath = prevSources, prevIgnored, prevRetired
				return false
			}
			return true
		}
	}
	return false
}

func (s *AGExternalSourceStore) Remove(id string, suppressRediscovery bool, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loadIfNeededLocked(now) || s.readOnlyFutureVersion {
		return false
	}
	prevSources, prevIgnored, prevRetired := s.cloneStateLocked()
	idx := -1
	for i := range s.sources {
		if s.sources[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	removed := s.sources[idx]
	s.sources = append(s.sources[:idx], s.sources[idx+1:]...)
	if removed.ID != MakeAGExternalSourceID(removed.RootPath) {
		if s.retiredIDsByPath == nil {
			s.retiredIDsByPath = map[string]string{}
		}
		s.retiredIDsByPath[removed.RootPath] = removed.ID
	}
	if suppressRediscovery && !s.isIgnoredLocked(removed.RootPath) {
		s.ignoredPaths = append(s.ignoredPaths, removed.RootPath)
	}
	if err := s.persistLocked(now); err != nil {
		s.sources, s.ignoredPaths, s.retiredIDsByPath = prevSources, prevIgnored, prevRetired
		return false
	}
	return true
}

// --- Source Attribution Store (`usage-monitor-attribution-v1.json`) ---

type AGConversationSourceAttribution struct {
	SourceID string                 `json:"sourceId"`
	Kind     AGTranscriptSourceKind `json:"kind"`
	Label    string                 `json:"label,omitempty"`
}

type agAttributionDiskFile struct {
	Version       int                                        `json:"version"`
	UpdatedAt     time.Time                                  `json:"updatedAt"`
	Conversations map[string]AGConversationSourceAttribution `json:"conversations"`
}

// AGSourceAttributionStore persists privacy-safe conversationId -> source attribution
// (never stores filesystem paths) alongside usage-monitor-ledger-v1.json.
type AGSourceAttributionStore struct {
	filePath              string
	mu                    sync.Mutex
	ioMu                  sync.Mutex
	conversations         map[string]AGConversationSourceAttribution
	loaded                bool
	readOnlyFutureVersion bool
	hasUnflushedChanges   bool
	lastFlushAt           time.Time
	mutationGen           uint64
	lastPersistedGen      uint64
	isClosed              bool
}

func NewAGSourceAttributionStore(filePath string) *AGSourceAttributionStore {
	return &AGSourceAttributionStore{
		filePath:      filePath,
		conversations: map[string]AGConversationSourceAttribution{},
	}
}

func (s *AGSourceAttributionStore) MergeAndPersist(
	live map[string]AGConversationSourceAttribution,
	now time.Time,
	forceFlush bool,
) map[string]AGConversationSourceAttribution {
	s.mu.Lock()
	canPersist := s.loadIfNeededLocked(now)
	for rawCID, attr := range live {
		cid := strings.TrimSpace(rawCID)
		if cid == "" || strings.TrimSpace(attr.SourceID) == "" {
			continue
		}
		norm := AGConversationSourceAttribution{
			SourceID: strings.TrimSpace(attr.SourceID),
			Kind:     attr.Kind,
			Label:    strings.TrimSpace(attr.Label),
		}
		if norm.Kind != AGSourceExternal {
			norm.Label = ""
		}
		if prev, ok := s.conversations[cid]; !ok || prev != norm {
			s.conversations[cid] = norm
			s.hasUnflushedChanges = true
			s.mutationGen++
		}
	}
	snap := maps.Clone(s.conversations)
	shouldFlush := canPersist && !s.readOnlyFutureVersion && !s.isClosed && s.hasUnflushedChanges &&
		(forceFlush || s.lastFlushAt.IsZero() || now.Sub(s.lastFlushAt) >= 2*time.Second)
	gen := s.mutationGen
	s.mu.Unlock()

	if shouldFlush {
		s.persistSnapshot(gen, snap, now, false)
	}
	return snap
}

func (s *AGSourceAttributionStore) Flush(now time.Time) {
	s.mu.Lock()
	canPersist := s.loadIfNeededLocked(now)
	if !canPersist || s.readOnlyFutureVersion || s.isClosed || !s.hasUnflushedChanges {
		s.mu.Unlock()
		return
	}
	gen := s.mutationGen
	snap := maps.Clone(s.conversations)
	s.mu.Unlock()
	s.persistSnapshot(gen, snap, now, false)
}

func (s *AGSourceAttributionStore) CloseAndFlush(now time.Time) {
	s.mu.Lock()
	canPersist := s.loadIfNeededLocked(now)
	s.isClosed = true
	shouldFlush := canPersist && !s.readOnlyFutureVersion && s.hasUnflushedChanges
	gen := s.mutationGen
	snap := maps.Clone(s.conversations)
	s.mu.Unlock()
	if shouldFlush {
		s.persistSnapshot(gen, snap, now, true)
	} else {
		s.ioMu.Lock()
		s.ioMu.Unlock()
	}
}

func (s *AGSourceAttributionStore) loadIfNeededLocked(now time.Time) bool {
	if s.loaded {
		return !s.readOnlyFutureVersion
	}
	if strings.TrimSpace(s.filePath) == "" {
		s.loaded = true
		return false
	}
	disk, status := LoadAGVersionedJSON[agAttributionDiskFile](s.filePath, 1, now)
	switch status {
	case AGJSONEmpty:
		s.loaded = true
		return true
	case AGJSONFutureVersion:
		s.readOnlyFutureVersion = true
		s.loaded = true
		return false
	case AGJSONUnreadable:
		return false
	case AGJSONLoaded:
		parsed := map[string]AGConversationSourceAttribution{}
		for cid, attr := range disk.Conversations {
			c := strings.TrimSpace(cid)
			if c == "" || strings.TrimSpace(attr.SourceID) == "" {
				continue
			}
			parsed[c] = attr
		}
		s.conversations = parsed
		s.loaded = true
		return true
	}
	return false
}

func (s *AGSourceAttributionStore) persistSnapshot(gen uint64, snap map[string]AGConversationSourceAttribution, now time.Time, allowWhenClosed bool) {
	if strings.TrimSpace(s.filePath) == "" {
		return
	}
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	if gen <= s.lastPersistedGen {
		return
	}
	s.mu.Lock()
	if (s.isClosed && !allowWhenClosed) || s.readOnlyFutureVersion {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	payload := agAttributionDiskFile{
		Version:       1,
		UpdatedAt:     now.UTC(),
		Conversations: snap,
	}
	if payload.Conversations == nil {
		payload.Conversations = map[string]AGConversationSourceAttribution{}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	if err := SaveAGVersionedJSON(s.filePath, data); err == nil {
		s.lastPersistedGen = gen
		s.mu.Lock()
		s.lastFlushAt = now
		if s.mutationGen == gen {
			s.hasUnflushedChanges = false
		}
		s.mu.Unlock()
	}
}

// FormatAGShortPath shortens a home-relative path with ~ prefix for compact UI display.
func FormatAGShortPath(raw, homeDir string) string {
	clean := filepath.Clean(strings.TrimSpace(raw))
	if homeDir != "" {
		cleanHome := filepath.Clean(homeDir)
		if AGPathsEqual(clean, cleanHome) {
			return "~"
		}
		prefix := cleanHome + string(filepath.Separator)
		if len(clean) > len(prefix) && strings.EqualFold(clean[:len(prefix)], prefix) {
			return "~" + string(filepath.Separator) + clean[len(prefix):]
		}
	}
	return clean
}

var _ = fmt.Sprintf
