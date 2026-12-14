package core

import (
	"encoding/json"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"
)

type AGCollaborationMode string

const (
	AGCollabSolo     AGCollaborationMode = "solo"
	AGCollabSwarm    AGCollaborationMode = "swarm"
	AGCollabTeamwork AGCollaborationMode = "teamwork"
	AGCollabSubagent AGCollaborationMode = "subagent"
)

func (m AGCollaborationMode) IsValid() bool {
	switch m {
	case AGCollabSolo, AGCollabSwarm, AGCollabTeamwork, AGCollabSubagent:
		return true
	default:
		return false
	}
}

func (m AGCollaborationMode) DisplayName(zh bool) string {
	switch m {
	case AGCollabSwarm:
		if zh {
			return "蜂群"
		}
		return "Swarm"
	case AGCollabTeamwork:
		return "Teamwork"
	case AGCollabSubagent:
		if zh {
			return "子代理"
		}
		return "Subagent"
	default:
		if zh {
			return "单会话"
		}
		return "Solo"
	}
}

type AGRawTopologyRow struct {
	ConversationID       string `json:"conversationId"`
	ParentConversationID string `json:"parentConversationId"`
	AgentName            string `json:"agentName"`
	NestingDepth         int    `json:"nestingDepth"`
}

type AGTopologyNode struct {
	ConversationID       string
	ParentConversationID string
	RootConversationID   string
	NestingDepth         int
	Mode                 AGCollaborationMode
	IsBuiltinSubagent    bool
}

// AGPersistedTopologyEntry stores privacy-safe collaboration topology (never stores titles,
// agent_name, prompts, file paths, or credentials) inside usage-monitor-topology-v1.json.
type AGPersistedTopologyEntry struct {
	ParentConversationID string              `json:"parentConversationId,omitempty"`
	RootConversationID   string              `json:"rootConversationId"`
	NestingDepth         int                 `json:"nestingDepth"`
	Mode                 AGCollaborationMode `json:"mode"`
	IsBuiltinSubagent    bool                `json:"isBuiltinSubagent,omitempty"`
}

const agMaxTopologyChainDepth = 16

var agBuiltinSubagentNames = map[string]bool{
	"browser":         true,
	"research":        true,
	"self":            true,
	"image-generator": true,
}

func IsAGBuiltinSubagentName(raw string) bool {
	return agBuiltinSubagentNames[strings.ToLower(strings.TrimSpace(raw))]
}

func IsAGTeamworkAgentName(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return lower == "teamwork" || strings.HasPrefix(lower, "teamwork_")
}

func isAGPersistedTopologyNonTrivial(cid string, e AGPersistedTopologyEntry) bool {
	return e.Mode != AGCollabSolo ||
		strings.TrimSpace(e.ParentConversationID) != "" ||
		e.RootConversationID != cid ||
		e.NestingDepth > 0 ||
		e.IsBuiltinSubagent
}

func shouldPreferRawTopologyRow(candidate, existing AGRawTopologyRow) bool {
	candHasParent := candidate.ParentConversationID != ""
	existHasParent := existing.ParentConversationID != ""
	if candHasParent != existHasParent {
		return candHasParent
	}
	candHasAgent := candidate.AgentName != ""
	existHasAgent := existing.AgentName != ""
	if candHasAgent != existHasAgent {
		return candHasAgent
	}
	if candidate.NestingDepth != existing.NestingDepth {
		return candidate.NestingDepth > existing.NestingDepth
	}
	return false
}

// MergeAGRawTopologyRows deterministically deduplicates raw rows across canonical DBs
// (non-empty parent > non-empty agentName > higher nestingDepth > earlier DB wins).
func MergeAGRawTopologyRows(dbRowLists [][]AGRawTopologyRow) []AGRawTopologyRow {
	order := make([]string, 0)
	byID := map[string]AGRawTopologyRow{}

	for _, rows := range dbRowLists {
		for _, r := range rows {
			cid := strings.TrimSpace(r.ConversationID)
			if cid == "" {
				continue
			}
			norm := AGRawTopologyRow{
				ConversationID:       cid,
				ParentConversationID: strings.TrimSpace(r.ParentConversationID),
				AgentName:            strings.TrimSpace(r.AgentName),
				NestingDepth:         max(0, r.NestingDepth),
			}
			if existing, ok := byID[cid]; !ok {
				order = append(order, cid)
				byID[cid] = norm
			} else if shouldPreferRawTopologyRow(norm, existing) {
				byID[cid] = norm
			}
		}
	}

	out := make([]AGRawTopologyRow, 0, len(order))
	for _, cid := range order {
		out = append(out, byID[cid])
	}
	return out
}

// ResolveMergedAGTopology runs the 3-pass graph-first classification algorithm, merging live DB rows,
// swarm.json coordinator markers, and persisted history with ancestor-chain stability validation.
func ResolveMergedAGTopology(
	liveRows []AGRawTopologyRow,
	swarmCoordinatorIDs map[string]bool,
	persisted map[string]AGPersistedTopologyEntry,
) (nodes map[string]AGTopologyNode, nextPersisted map[string]AGPersistedTopologyEntry) {
	deduped := MergeAGRawTopologyRows([][]AGRawTopologyRow{liveRows})
	liveByID := make(map[string]AGRawTopologyRow, len(deduped))
	for _, r := range deduped {
		liveByID[r.ConversationID] = r
	}

	cleanPersisted := make(map[string]AGPersistedTopologyEntry, len(persisted))
	for rawCID, e := range persisted {
		cid := strings.TrimSpace(rawCID)
		if cid == "" || !e.Mode.IsValid() || e.NestingDepth < 0 {
			continue
		}
		root := strings.TrimSpace(e.RootConversationID)
		if root == "" {
			root = cid
		}
		cleanPersisted[cid] = AGPersistedTopologyEntry{
			ParentConversationID: strings.TrimSpace(e.ParentConversationID),
			RootConversationID:   root,
			NestingDepth:         max(0, e.NestingDepth),
			Mode:                 e.Mode,
			IsBuiltinSubagent:    e.IsBuiltinSubagent,
		}
	}

	allIDsMap := make(map[string]bool, len(liveByID)+len(cleanPersisted))
	for cid := range liveByID {
		allIDsMap[cid] = true
	}
	for cid := range cleanPersisted {
		allIDsMap[cid] = true
	}
	allIDs := make([]string, 0, len(allIDsMap))
	for cid := range allIDsMap {
		allIDs = append(allIDs, cid)
	}
	sort.Strings(allIDs)

	// Pass 1: Merged parent-edge graph & depth.
	mergedParent := make(map[string]string, len(allIDs))
	mergedDepth := make(map[string]int, len(allIDs))
	for _, cid := range allIDs {
		live, hasLive := liveByID[cid]
		prev, hasPrev := cleanPersisted[cid]

		var liveParent, prevParent string
		if hasLive {
			liveParent = live.ParentConversationID
		}
		if hasPrev {
			prevParent = prev.ParentConversationID
		}
		if liveParent != "" {
			mergedParent[cid] = liveParent
		} else if prevParent != "" {
			mergedParent[cid] = prevParent
		}

		switch {
		case hasLive && hasPrev:
			if liveParent != "" {
				mergedDepth[cid] = live.NestingDepth
			} else {
				mergedDepth[cid] = max(prev.NestingDepth, live.NestingDepth)
			}
		case hasLive:
			mergedDepth[cid] = live.NestingDepth
		case hasPrev:
			mergedDepth[cid] = prev.NestingDepth
		}
	}

	// Pass 2: Graph-first ancestor chains & root resolution.
	chains := make(map[string][]string, len(allIDs))
	roots := make(map[string]string, len(allIDs))
	for _, cid := range allIDs {
		chain := []string{cid}
		visited := map[string]bool{cid: true}
		cursor := mergedParent[cid]
		hops := 0
		for cursor != "" && hops < agMaxTopologyChainDepth && !visited[cursor] {
			visited[cursor] = true
			chain = append(chain, cursor)
			hops++
			cursor = mergedParent[cursor]
		}
		tail := chain[len(chain)-1]
		if _, tailLive := liveByID[tail]; !tailLive && mergedParent[tail] == "" {
			if tailPrev, ok := cleanPersisted[tail]; ok && tailPrev.RootConversationID != "" &&
				tailPrev.RootConversationID != tail && hops < agMaxTopologyChainDepth && !visited[tailPrev.RootConversationID] {
				chain = append(chain, tailPrev.RootConversationID)
			}
		}
		chains[cid] = chain
		roots[cid] = chain[len(chain)-1]
	}

	isSameTree := func(id string) bool {
		prev, ok := cleanPersisted[id]
		if !ok {
			return false
		}
		if mergedParent[id] != prev.ParentConversationID || roots[id] != prev.RootConversationID {
			return false
		}
		chain := chains[id]
		for i := 1; i < len(chain); i++ {
			anc := chain[i]
			if ancPrev, hasAnc := cleanPersisted[anc]; hasAnc {
				if mergedParent[anc] != ancPrev.ParentConversationID || roots[anc] != ancPrev.RootConversationID {
					return false
				}
			}
		}
		return true
	}

	// Pass 3: Evidence-aware 4-category mode classification.
	nodes = make(map[string]AGTopologyNode, len(allIDs))
	nextPersisted = make(map[string]AGPersistedTopologyEntry)
	for _, cid := range allIDs {
		chain := chains[cid]
		parentID := mergedParent[cid]
		rootID := roots[cid]
		live, hasLive := liveByID[cid]
		prev, hasPrev := cleanPersisted[cid]

		hasLiveTeamwork := false
		for _, id := range chain {
			if r, ok := liveByID[id]; ok && IsAGTeamworkAgentName(r.AgentName) {
				hasLiveTeamwork = true
				break
			}
		}
		hasPersistedTeamwork := false
		for _, id := range chain {
			if p, ok := cleanPersisted[id]; ok && p.Mode == AGCollabTeamwork && isSameTree(id) {
				hasPersistedTeamwork = true
				break
			}
		}

		isBuiltin := false
		if hasLive {
			if live.AgentName != "" {
				isBuiltin = IsAGBuiltinSubagentName(live.AgentName)
			} else if hasPrev && prev.IsBuiltinSubagent && parentID == prev.ParentConversationID {
				isBuiltin = true
			}
		} else if hasPrev && prev.IsBuiltinSubagent {
			isBuiltin = true
		}

		hasLiveSwarmAnc := false
		for i := 1; i < len(chain); i++ {
			if swarmCoordinatorIDs[chain[i]] {
				hasLiveSwarmAnc = true
				break
			}
		}
		hasPersistedSwarm := hasPrev && prev.Mode == AGCollabSwarm && isSameTree(cid)

		var mode AGCollaborationMode
		switch {
		case hasLiveTeamwork || hasPersistedTeamwork:
			mode = AGCollabTeamwork
		case parentID == "":
			mode = AGCollabSolo
		case isBuiltin:
			mode = AGCollabSubagent
		case hasLiveSwarmAnc || hasPersistedSwarm:
			mode = AGCollabSwarm
		default:
			mode = AGCollabSubagent
		}

		effectiveBuiltin := (mode == AGCollabSubagent) && isBuiltin
		depth := mergedDepth[cid]

		nodes[cid] = AGTopologyNode{
			ConversationID:       cid,
			ParentConversationID: parentID,
			RootConversationID:   rootID,
			NestingDepth:         depth,
			Mode:                 mode,
			IsBuiltinSubagent:    effectiveBuiltin,
		}
		pe := AGPersistedTopologyEntry{
			ParentConversationID: parentID,
			RootConversationID:   rootID,
			NestingDepth:         depth,
			Mode:                 mode,
			IsBuiltinSubagent:    effectiveBuiltin,
		}
		if isAGPersistedTopologyNonTrivial(cid, pe) {
			nextPersisted[cid] = pe
		}
	}
	return nodes, nextPersisted
}

// MergeAGMirrorTopology merges a read-only mirror topology map into local persisted entries,
// preserving local parents on parent conflicts and upgrading modes monotonically.
func MergeAGMirrorTopology(local, mirror map[string]AGPersistedTopologyEntry) map[string]AGPersistedTopologyEntry {
	allIDsMap := make(map[string]bool, len(local)+len(mirror))
	for cid := range local {
		allIDsMap[cid] = true
	}
	for cid := range mirror {
		allIDsMap[cid] = true
	}
	allIDs := make([]string, 0, len(allIDsMap))
	for cid := range allIDsMap {
		allIDs = append(allIDs, cid)
	}
	sort.Strings(allIDs)

	type interimEntry struct {
		parent       string
		fallbackRoot string
		depth        int
		mode         AGCollaborationMode
		builtin      bool
	}
	interim := make(map[string]interimEntry, len(allIDs))

	for _, cid := range allIDs {
		loc, hasLoc := local[cid]
		mir, hasMir := mirror[cid]
		switch {
		case hasLoc && !hasMir:
			interim[cid] = interimEntry{
				parent:       loc.ParentConversationID,
				fallbackRoot: loc.RootConversationID,
				depth:        loc.NestingDepth,
				mode:         loc.Mode,
				builtin:      loc.IsBuiltinSubagent,
			}
		case !hasLoc && hasMir:
			interim[cid] = interimEntry{
				parent:       mir.ParentConversationID,
				fallbackRoot: mir.RootConversationID,
				depth:        mir.NestingDepth,
				mode:         mir.Mode,
				builtin:      mir.IsBuiltinSubagent,
			}
		case hasLoc && hasMir:
			if loc.ParentConversationID != "" && mir.ParentConversationID != "" &&
				loc.ParentConversationID != mir.ParentConversationID {
				interim[cid] = interimEntry{
					parent:       loc.ParentConversationID,
					fallbackRoot: loc.RootConversationID,
					depth:        loc.NestingDepth,
					mode:         loc.Mode,
					builtin:      loc.IsBuiltinSubagent,
				}
				continue
			}
			chosenParent := loc.ParentConversationID
			if chosenParent == "" {
				chosenParent = mir.ParentConversationID
			}
			depth := max(loc.NestingDepth, mir.NestingDepth)

			var mode AGCollaborationMode
			builtin := false
			switch {
			case loc.Mode == AGCollabTeamwork || mir.Mode == AGCollabTeamwork:
				mode = AGCollabTeamwork
			case loc.IsBuiltinSubagent:
				mode = AGCollabSubagent
				builtin = true
			case mir.IsBuiltinSubagent:
				mode = AGCollabSubagent
				builtin = true
			case loc.Mode == AGCollabSwarm || mir.Mode == AGCollabSwarm:
				mode = AGCollabSwarm
			case loc.Mode == AGCollabSubagent || mir.Mode == AGCollabSubagent:
				mode = AGCollabSubagent
			default:
				mode = AGCollabSolo
			}

			fallbackRoot := ""
			if loc.RootConversationID != "" && loc.RootConversationID != cid && loc.RootConversationID != chosenParent {
				fallbackRoot = loc.RootConversationID
			} else if mir.RootConversationID != "" && mir.RootConversationID != cid && mir.RootConversationID != chosenParent {
				fallbackRoot = mir.RootConversationID
			} else if loc.RootConversationID != "" {
				fallbackRoot = loc.RootConversationID
			} else {
				fallbackRoot = mir.RootConversationID
			}

			interim[cid] = interimEntry{
				parent:       chosenParent,
				fallbackRoot: fallbackRoot,
				depth:        depth,
				mode:         mode,
				builtin:      builtin,
			}
		}
	}

	out := make(map[string]AGPersistedTopologyEntry)
	for _, cid := range allIDs {
		in := interim[cid]
		cursor := in.parent
		root := cid
		visited := map[string]bool{cid: true}
		hops := 0
		for cursor != "" && hops < agMaxTopologyChainDepth && !visited[cursor] {
			visited[cursor] = true
			root = cursor
			hops++
			if anc, ok := interim[cursor]; ok {
				cursor = anc.parent
			} else {
				break
			}
		}
		if anc, ok := interim[root]; !ok || anc.parent == "" {
			if curEntry, hasCur := interim[root]; hasCur && curEntry.fallbackRoot != "" &&
				curEntry.fallbackRoot != root && hops < agMaxTopologyChainDepth && !visited[curEntry.fallbackRoot] {
				root = curEntry.fallbackRoot
			} else if in.fallbackRoot != "" && in.parent == "" && in.fallbackRoot != cid {
				root = in.fallbackRoot
			}
		}

		pe := AGPersistedTopologyEntry{
			ParentConversationID: in.parent,
			RootConversationID:   root,
			NestingDepth:         max(0, in.depth),
			Mode:                 in.mode,
			IsBuiltinSubagent:    in.builtin,
		}
		if isAGPersistedTopologyNonTrivial(cid, pe) {
			out[cid] = pe
		}
	}
	return out
}

type agTopologyDiskFile struct {
	Version       int                        `json:"version"`
	UpdatedAt     time.Time                  `json:"updatedAt"`
	Conversations map[string]json.RawMessage `json:"conversations"`
}

type agTopologyWriteFile struct {
	Version       int                                 `json:"version"`
	UpdatedAt     time.Time                           `json:"updatedAt"`
	Conversations map[string]AGPersistedTopologyEntry `json:"conversations"`
}

// AGTopologyStore persists privacy-safe conversation parent/root/collaboration-mode metadata
// inside usage-monitor-topology-v1.json with lossy entry decoding and futureVersion protection.
type AGTopologyStore struct {
	filePath              string
	mu                    sync.Mutex
	ioMu                  sync.Mutex
	conversations         map[string]AGPersistedTopologyEntry
	loaded                bool
	readOnlyFutureVersion bool
	hasUnflushedChanges   bool
	lastFlushAt           time.Time
	mutationGen           uint64
	lastPersistedGen      uint64
	isClosed              bool
}

func NewAGTopologyStore(filePath string) *AGTopologyStore {
	return &AGTopologyStore{
		filePath:      filePath,
		conversations: map[string]AGPersistedTopologyEntry{},
	}
}

func (s *AGTopologyStore) Snapshot() map[string]AGPersistedTopologyEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.loadIfNeededLocked(time.Now())
	return maps.Clone(s.conversations)
}

func (s *AGTopologyStore) IsReadOnlyFutureVersion() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.loadIfNeededLocked(time.Now())
	return s.readOnlyFutureVersion
}

// MergeAndPersist computes merged topology nodes, updates persisted entries if changed,
// and flushes atomically (debounced to >= 2s unless forceFlush is true).
func (s *AGTopologyStore) MergeAndPersist(
	liveRows []AGRawTopologyRow,
	swarmCoordinatorIDs map[string]bool,
	now time.Time,
	forceFlush bool,
) map[string]AGTopologyNode {
	s.mu.Lock()
	canPersist := s.loadIfNeededLocked(now)
	nodes, nextPersisted := ResolveMergedAGTopology(liveRows, swarmCoordinatorIDs, s.conversations)

	var gen uint64
	var shouldFlush bool
	var snapshot map[string]AGPersistedTopologyEntry

	if !agPersistedTopologiesEqual(s.conversations, nextPersisted) {
		s.conversations = nextPersisted
		s.hasUnflushedChanges = true
		s.mutationGen++
	}
	if canPersist && !s.readOnlyFutureVersion && !s.isClosed && s.hasUnflushedChanges {
		if forceFlush || s.lastFlushAt.IsZero() || now.Sub(s.lastFlushAt) >= 2*time.Second {
			shouldFlush = true
			gen = s.mutationGen
			snapshot = maps.Clone(s.conversations)
		}
	}
	s.mu.Unlock()

	if shouldFlush {
		s.persistSnapshot(gen, snapshot, now, false)
	}
	return nodes
}

func (s *AGTopologyStore) Flush(now time.Time) {
	s.mu.Lock()
	canPersist := s.loadIfNeededLocked(now)
	if !canPersist || s.readOnlyFutureVersion || s.isClosed || !s.hasUnflushedChanges {
		s.mu.Unlock()
		return
	}
	gen := s.mutationGen
	snapshot := maps.Clone(s.conversations)
	s.mu.Unlock()
	s.persistSnapshot(gen, snapshot, now, false)
}

func (s *AGTopologyStore) CloseAndFlush(now time.Time) {
	s.mu.Lock()
	canPersist := s.loadIfNeededLocked(now)
	s.isClosed = true
	shouldFlush := canPersist && !s.readOnlyFutureVersion && s.hasUnflushedChanges
	gen := s.mutationGen
	snapshot := maps.Clone(s.conversations)
	s.mu.Unlock()

	if shouldFlush {
		s.persistSnapshot(gen, snapshot, now, true)
	} else {
		// Drain any in-flight persist operation before returning.
		s.ioMu.Lock()
		s.ioMu.Unlock()
	}
}

func (s *AGTopologyStore) loadIfNeededLocked(now time.Time) bool {
	if s.loaded {
		return !s.readOnlyFutureVersion
	}
	if strings.TrimSpace(s.filePath) == "" {
		s.loaded = true
		return false
	}
	rawFile, status := LoadAGVersionedJSON[agTopologyDiskFile](s.filePath, 1, now)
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
		parsed := make(map[string]AGPersistedTopologyEntry, len(rawFile.Conversations))
		for rawCID, msg := range rawFile.Conversations {
			cid := strings.TrimSpace(rawCID)
			if cid == "" {
				continue
			}
			var e AGPersistedTopologyEntry
			if err := json.Unmarshal(msg, &e); err != nil {
				continue
			}
			e.ParentConversationID = strings.TrimSpace(e.ParentConversationID)
			e.RootConversationID = strings.TrimSpace(e.RootConversationID)
			if e.RootConversationID == "" || e.NestingDepth < 0 || !e.Mode.IsValid() {
				continue
			}
			if e.Mode != AGCollabSubagent {
				e.IsBuiltinSubagent = false
			}
			if isAGPersistedTopologyNonTrivial(cid, e) {
				parsed[cid] = e
			}
		}
		s.conversations = parsed
		s.loaded = true
		return true
	}
	return false
}

func (s *AGTopologyStore) persistSnapshot(gen uint64, snapshot map[string]AGPersistedTopologyEntry, now time.Time, allowWhenClosed bool) {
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

	payload := agTopologyWriteFile{
		Version:       1,
		UpdatedAt:     now.UTC(),
		Conversations: snapshot,
	}
	if payload.Conversations == nil {
		payload.Conversations = map[string]AGPersistedTopologyEntry{}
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

func agPersistedTopologiesEqual(a, b map[string]AGPersistedTopologyEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || va != vb {
			return false
		}
	}
	return true
}
