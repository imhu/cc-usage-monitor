package core

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

type AGRunningAgentSource string

const (
	AGAgentDesktop  AGRunningAgentSource = "desktop"
	AGAgentCLI      AGRunningAgentSource = "cli"
	AGAgentExternal AGRunningAgentSource = "external"
)

type AGRunningAgentInfo struct {
	ID             string
	Title          string
	Source         AGRunningAgentSource
	SourceID       string
	SourceLabel    string
	SubagentCount  int
	LastModifiedAt *time.Time
}

type AGExternalAgentDBSpec struct {
	SourceID     string
	Label        string
	DatabasePath string
	ProcessAlive bool
}

type AGRunningAgentSummary struct {
	DesktopAgents  []AGRunningAgentInfo
	CLIAgents      []AGRunningAgentInfo
	ExternalAgents []AGRunningAgentInfo
}

func (s AGRunningAgentSummary) DesktopCount() int  { return len(s.DesktopAgents) }
func (s AGRunningAgentSummary) CLICount() int      { return len(s.CLIAgents) }
func (s AGRunningAgentSummary) ExternalCount() int { return len(s.ExternalAgents) }
func (s AGRunningAgentSummary) TotalCount() int {
	return len(s.DesktopAgents) + len(s.CLIAgents) + len(s.ExternalAgents)
}

func (s AGRunningAgentSummary) AllAgents() []AGRunningAgentInfo {
	all := make([]AGRunningAgentInfo, 0, s.TotalCount())
	all = append(all, s.DesktopAgents...)
	all = append(all, s.CLIAgents...)
	all = append(all, s.ExternalAgents...)
	sort.Slice(all, func(i, j int) bool {
		var ti, tj int64
		if all[i].LastModifiedAt != nil {
			ti = all[i].LastModifiedAt.UnixNano()
		}
		if all[j].LastModifiedAt != nil {
			tj = all[j].LastModifiedAt.UnixNano()
		}
		if ti != tj {
			return ti > tj
		}
		return all[i].ID < all[j].ID
	})
	return all
}

type agRawStatusRow struct {
	id         string
	title      string
	status     string
	killed     int
	depth      int
	parentID   string
	rawSource  string
	modAt      *time.Time
	modRawTime string
}

type agRawStatusCacheEntry struct {
	signature    string
	hasSignature bool
	rows         []agRawStatusRow
}

type agRawTopologyCacheEntry struct {
	signature    string
	hasSignature bool
	rows         []AGRawTopologyRow
}

type agDBReadStatus int

const (
	agDBSuccess agDBReadStatus = iota
	agDBBusy
	agDBUnavailable
)

// AGRunningAgentDetector queries Antigravity conversation_summaries.db strictly read-only,
// caching verified raw rows by DB/WAL/SHM/journal signature and falling back cleanly on SQLITE_BUSY.
type AGRunningAgentDetector struct {
	mu            sync.Mutex
	statusCache   map[string]*agRawStatusCacheEntry
	topologyCache map[string]*agRawTopologyCacheEntry
}

func NewAGRunningAgentDetector() *AGRunningAgentDetector {
	return &AGRunningAgentDetector{
		statusCache:   map[string]*agRawStatusCacheEntry{},
		topologyCache: map[string]*agRawTopologyCacheEntry{},
	}
}

func sqliteReadOnlyBusyURI(dbPath string, timeoutMs int) string {
	slashed := filepath.ToSlash(filepath.Clean(dbPath))
	u := url.URL{
		Scheme:   "file",
		Path:     slashed,
		RawQuery: fmt.Sprintf("mode=ro&_pragma=busy_timeout(%d)&_pragma=query_only(ON)", max(50, timeoutMs)),
	}
	if len(u.Path) >= 2 && u.Path[1] == ':' {
		u.Path = "/" + u.Path
	}
	return u.String()
}

func isSQLiteBusyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "sqlite_locked") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}

func (d *AGRunningAgentDetector) loadRawStatusRowsLocked(rawPath string) ([]agRawStatusRow, bool) {
	if d.statusCache == nil {
		d.statusCache = map[string]*agRawStatusCacheEntry{}
	}
	canon, ok := CanonicalizeAGPath(rawPath)
	if !ok {
		return nil, false
	}
	cacheKey := AGPathKey(canon)

	preSig, sigOK := AGDatabaseFileSignature(canon)
	if !sigOK {
		delete(d.statusCache, cacheKey)
		return nil, false
	}
	if entry, exists := d.statusCache[cacheKey]; exists && entry.hasSignature && entry.signature == preSig {
		return entry.rows, true
	}

	rows, st := queryAGRawStatusRows(canon)
	switch st {
	case agDBSuccess:
		postSig, postOK := AGDatabaseFileSignature(canon)
		if !postOK {
			delete(d.statusCache, cacheKey)
			return nil, false
		}
		if postSig == preSig {
			d.statusCache[cacheKey] = &agRawStatusCacheEntry{
				signature:    preSig,
				hasSignature: true,
				rows:         rows,
			}
		} else {
			d.statusCache[cacheKey] = &agRawStatusCacheEntry{
				hasSignature: false,
				rows:         rows,
			}
		}
		return rows, true
	case agDBBusy:
		if entry, exists := d.statusCache[cacheKey]; exists {
			return entry.rows, true
		}
		return nil, false
	default:
		delete(d.statusCache, cacheKey)
		return nil, false
	}
}

func (d *AGRunningAgentDetector) loadRawTopologyRowsLocked(rawPath string) ([]AGRawTopologyRow, bool) {
	if d.topologyCache == nil {
		d.topologyCache = map[string]*agRawTopologyCacheEntry{}
	}
	canon, ok := CanonicalizeAGPath(rawPath)
	if !ok {
		return nil, false
	}
	cacheKey := AGPathKey(canon)

	preSig, sigOK := AGDatabaseFileSignature(canon)
	if !sigOK {
		delete(d.topologyCache, cacheKey)
		return nil, false
	}
	if entry, exists := d.topologyCache[cacheKey]; exists && entry.hasSignature && entry.signature == preSig {
		return entry.rows, true
	}

	rows, st := queryAGRawTopologyRows(canon)
	switch st {
	case agDBSuccess:
		postSig, postOK := AGDatabaseFileSignature(canon)
		if !postOK {
			delete(d.topologyCache, cacheKey)
			return nil, false
		}
		if postSig == preSig {
			d.topologyCache[cacheKey] = &agRawTopologyCacheEntry{
				signature:    preSig,
				hasSignature: true,
				rows:         rows,
			}
		} else {
			d.topologyCache[cacheKey] = &agRawTopologyCacheEntry{
				hasSignature: false,
				rows:         rows,
			}
		}
		return rows, true
	case agDBBusy:
		if entry, exists := d.topologyCache[cacheKey]; exists {
			return entry.rows, true
		}
		return nil, false
	default:
		delete(d.topologyCache, cacheKey)
		return nil, false
	}
}

func queryAGRawStatusRows(dbPath string) ([]agRawStatusRow, agDBReadStatus) {
	db, err := sql.Open("sqlite", sqliteReadOnlyBusyURI(dbPath, 500))
	if err != nil {
		if isSQLiteBusyErr(err) {
			return nil, agDBBusy
		}
		return nil, agDBUnavailable
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		if isSQLiteBusyErr(err) {
			return nil, agDBBusy
		}
		return nil, agDBUnavailable
	}
	defer tx.Rollback()

	infoRows, err := tx.QueryContext(ctx, `PRAGMA table_info(conversation_summaries);`)
	if err != nil {
		if isSQLiteBusyErr(err) {
			return nil, agDBBusy
		}
		return nil, agDBUnavailable
	}
	cols := map[string]bool{}
	for infoRows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt sql.NullString
		if err := infoRows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err == nil {
			cols[strings.ToLower(strings.TrimSpace(name))] = true
		}
	}
	infoErr := infoRows.Err()
	_ = infoRows.Close()
	if infoErr != nil {
		if isSQLiteBusyErr(infoErr) {
			return nil, agDBBusy
		}
		return nil, agDBUnavailable
	}
	hasSource := cols["source"]

	query := `
		SELECT conversation_id, COALESCE(title, ''), COALESCE(status, ''), COALESCE(killed, 0),
		       COALESCE(nesting_depth, 0), COALESCE(parent_conversation_id, ''), COALESCE(last_modified_time, '')
		FROM conversation_summaries
	`
	if hasSource {
		query = `
			SELECT conversation_id, COALESCE(title, ''), COALESCE(status, ''), COALESCE(killed, 0),
			       COALESCE(nesting_depth, 0), COALESCE(parent_conversation_id, ''), COALESCE(last_modified_time, ''), COALESCE(source, '')
			FROM conversation_summaries
		`
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		if isSQLiteBusyErr(err) {
			return nil, agDBBusy
		}
		return nil, agDBUnavailable
	}
	defer rows.Close()

	var collected []agRawStatusRow
	for rows.Next() {
		var id, title, status, parentID, rawTime, rawSource string
		var killed, depth int
		if hasSource {
			if err := rows.Scan(&id, &title, &status, &killed, &depth, &parentID, &rawTime, &rawSource); err != nil {
				continue
			}
		} else {
			if err := rows.Scan(&id, &title, &status, &killed, &depth, &parentID, &rawTime); err != nil {
				continue
			}
		}
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		var modPtr *time.Time
		if ts, ok := ParseSQLiteAGTimestamp(rawTime); ok {
			modPtr = &ts
		}
		collected = append(collected, agRawStatusRow{
			id:         id,
			title:      strings.TrimSpace(title),
			status:     strings.TrimSpace(status),
			killed:     killed,
			depth:      max(0, depth),
			parentID:   strings.TrimSpace(parentID),
			rawSource:  strings.TrimSpace(rawSource),
			modAt:      modPtr,
			modRawTime: rawTime,
		})
	}
	if err := rows.Err(); err != nil {
		if isSQLiteBusyErr(err) {
			return nil, agDBBusy
		}
		return nil, agDBUnavailable
	}
	return collected, agDBSuccess
}

func queryAGRawTopologyRows(dbPath string) ([]AGRawTopologyRow, agDBReadStatus) {
	db, err := sql.Open("sqlite", sqliteReadOnlyBusyURI(dbPath, 500))
	if err != nil {
		if isSQLiteBusyErr(err) {
			return nil, agDBBusy
		}
		return nil, agDBUnavailable
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		if isSQLiteBusyErr(err) {
			return nil, agDBBusy
		}
		return nil, agDBUnavailable
	}
	defer tx.Rollback()

	infoRows, err := tx.QueryContext(ctx, `PRAGMA table_info(conversation_summaries);`)
	if err != nil {
		if isSQLiteBusyErr(err) {
			return nil, agDBBusy
		}
		return nil, agDBUnavailable
	}
	cols := map[string]bool{}
	for infoRows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt sql.NullString
		if err := infoRows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err == nil {
			cols[strings.ToLower(strings.TrimSpace(name))] = true
		}
	}
	infoErr := infoRows.Err()
	_ = infoRows.Close()
	if infoErr != nil {
		if isSQLiteBusyErr(infoErr) {
			return nil, agDBBusy
		}
		return nil, agDBUnavailable
	}
	if !cols["conversation_id"] || !cols["parent_conversation_id"] || !cols["nesting_depth"] {
		return nil, agDBUnavailable
	}
	hasAgentName := cols["agent_name"]

	query := `SELECT COALESCE(conversation_id, ''), COALESCE(parent_conversation_id, ''), COALESCE(nesting_depth, 0) FROM conversation_summaries`
	if hasAgentName {
		query = `SELECT COALESCE(conversation_id, ''), COALESCE(parent_conversation_id, ''), COALESCE(agent_name, ''), COALESCE(nesting_depth, 0) FROM conversation_summaries`
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		if isSQLiteBusyErr(err) {
			return nil, agDBBusy
		}
		return nil, agDBUnavailable
	}
	defer rows.Close()

	var out []AGRawTopologyRow
	for rows.Next() {
		var cid, parent, agentName string
		var depth int
		if hasAgentName {
			if err := rows.Scan(&cid, &parent, &agentName, &depth); err != nil {
				continue
			}
		} else {
			if err := rows.Scan(&cid, &parent, &depth); err != nil {
				continue
			}
		}
		cid = strings.TrimSpace(cid)
		if cid == "" {
			continue
		}
		out = append(out, AGRawTopologyRow{
			ConversationID:       cid,
			ParentConversationID: strings.TrimSpace(parent),
			AgentName:            strings.TrimSpace(agentName),
			NestingDepth:         max(0, depth),
		})
	}
	if err := rows.Err(); err != nil {
		if isSQLiteBusyErr(err) {
			return nil, agDBBusy
		}
		return nil, agDBUnavailable
	}
	return out, agDBSuccess
}

func buildAGRunningAgentsFromRaw(rawRows []agRawStatusRow, source AGRunningAgentSource, sourceID, sourceLabel string, now time.Time, maxStale time.Duration) []AGRunningAgentInfo {
	cutoff := now.Add(-maxStale)
	var collected []agRawStatusRow
	for _, r := range rawRows {
		if r.status != "CASCADE_RUN_STATUS_RUNNING" || r.killed != 0 {
			continue
		}
		// Exclude mirrored CLI trajectories from Desktop running count to prevent double counting.
		if source == AGAgentDesktop && r.rawSource == "CORTEX_TRAJECTORY_SOURCE_CLI" {
			continue
		}
		if r.modAt == nil || r.modAt.Before(cutoff) {
			continue
		}
		collected = append(collected, r)
	}
	if len(collected) == 0 {
		return nil
	}

	var topLevel []agRawStatusRow
	topIDs := make(map[string]bool)
	parentByID := make(map[string]string)

	for _, r := range collected {
		if r.parentID != "" {
			parentByID[r.id] = r.parentID
		}
		if r.depth == 0 {
			topLevel = append(topLevel, r)
			topIDs[r.id] = true
		}
	}

	subagentCounts := make(map[string]int)
	for _, r := range collected {
		if r.depth <= 0 {
			continue
		}
		cursor := r.parentID
		visited := map[string]bool{r.id: true}
		for cursor != "" && !visited[cursor] {
			visited[cursor] = true
			if topIDs[cursor] {
				subagentCounts[cursor]++
				break
			}
			cursor = parentByID[cursor]
		}
	}

	sort.Slice(topLevel, func(i, j int) bool {
		var ti, tj int64
		if topLevel[i].modAt != nil {
			ti = topLevel[i].modAt.UnixNano()
		}
		if topLevel[j].modAt != nil {
			tj = topLevel[j].modAt.UnixNano()
		}
		if ti != tj {
			return ti > tj
		}
		return topLevel[i].id < topLevel[j].id
	})

	out := make([]AGRunningAgentInfo, 0, len(topLevel))
	for _, r := range topLevel {
		title := r.title
		if title == "" {
			if len(r.id) > 8 {
				title = r.id[:8]
			} else {
				title = r.id
			}
		}
		out = append(out, AGRunningAgentInfo{
			ID:             r.id,
			Title:          title,
			Source:         source,
			SourceID:       sourceID,
			SourceLabel:    sourceLabel,
			SubagentCount:  subagentCounts[r.id],
			LastModifiedAt: r.modAt,
		})
	}
	return out
}

func reconcileRawStatusLists(lists [][]agRawStatusRow) []agRawStatusRow {
	order := make([]string, 0)
	byID := map[string]agRawStatusRow{}
	for _, list := range lists {
		for _, r := range list {
			existing, ok := byID[r.id]
			if !ok {
				order = append(order, r.id)
				byID[r.id] = r
				continue
			}
			var rNs, eNs int64
			if r.modAt != nil {
				rNs = r.modAt.UnixNano()
			}
			if existing.modAt != nil {
				eNs = existing.modAt.UnixNano()
			}
			if rNs > eNs {
				if r.title == "" && existing.title != "" {
					r.title = existing.title
				}
				byID[r.id] = r
			} else if existing.title == "" && r.title != "" {
				existing.title = r.title
				byID[r.id] = existing
			}
		}
	}
	out := make([]agRawStatusRow, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}
	return out
}

func (d *AGRunningAgentDetector) Detect(desktopDBPath, cliDBPath string, desktopAlive, cliAlive bool, now time.Time) AGRunningAgentSummary {
	var desk []string
	if strings.TrimSpace(desktopDBPath) != "" {
		desk = []string{desktopDBPath}
	}
	return d.DetectMulti(desk, cliDBPath, desktopAlive, cliAlive, nil, now)
}

func (d *AGRunningAgentDetector) DetectMulti(
	desktopDBPaths []string,
	cliDBPath string,
	desktopAlive, cliAlive bool,
	externalSpecs []AGExternalAgentDBSpec,
	now time.Time,
) AGRunningAgentSummary {
	d.mu.Lock()
	defer d.mu.Unlock()

	const maxStale = 6 * time.Hour
	seenDBs := map[string]bool{}
	markSeen := func(p string) (string, bool) {
		canon, ok := CanonicalizeAGPath(p)
		if !ok {
			return "", false
		}
		k := AGPathKey(canon)
		if seenDBs[k] {
			return "", false
		}
		seenDBs[k] = true
		return canon, true
	}

	var desktopAgents []AGRunningAgentInfo
	var deskLists [][]agRawStatusRow
	for _, rawP := range desktopDBPaths {
		canon, ok := markSeen(rawP)
		if !ok {
			continue
		}
		if desktopAlive {
			if rows, hit := d.loadRawStatusRowsLocked(canon); hit {
				deskLists = append(deskLists, rows)
			}
		}
	}
	if desktopAlive && len(deskLists) > 0 {
		merged := reconcileRawStatusLists(deskLists)
		desktopAgents = buildAGRunningAgentsFromRaw(merged, AGAgentDesktop, "desktop", "", now, maxStale)
	}

	var cliAgents []AGRunningAgentInfo
	if canonCLI, ok := markSeen(cliDBPath); ok && cliAlive {
		if rows, hit := d.loadRawStatusRowsLocked(canonCLI); hit {
			cliAgents = buildAGRunningAgentsFromRaw(rows, AGAgentCLI, "cli", "", now, maxStale)
		}
	}

	var externalAgents []AGRunningAgentInfo
	for _, spec := range externalSpecs {
		canonExt, ok := markSeen(spec.DatabasePath)
		if !ok || !spec.ProcessAlive {
			continue
		}
		if rows, hit := d.loadRawStatusRowsLocked(canonExt); hit {
			list := buildAGRunningAgentsFromRaw(rows, AGAgentExternal, spec.SourceID, spec.Label, now, maxStale)
			externalAgents = append(externalAgents, list...)
		}
	}

	return AGRunningAgentSummary{
		DesktopAgents:  desktopAgents,
		CLIAgents:      cliAgents,
		ExternalAgents: externalAgents,
	}
}

// LoadKnownTitles returns known non-empty conversation titles across desktop, CLI, and external
// summary DBs using the signature-validated status cache (zero extra SQLite opens when unchanged).
func (d *AGRunningAgentDetector) LoadKnownTitles(desktopDBPaths []string, cliDBPath string, additionalDBPaths []string) map[string]string {
	d.mu.Lock()
	defer d.mu.Unlock()

	titles := map[string]string{}
	seen := map[string]bool{}
	scan := func(rawPath string) {
		canon, ok := CanonicalizeAGPath(rawPath)
		if !ok {
			return
		}
		k := AGPathKey(canon)
		if seen[k] {
			return
		}
		seen[k] = true
		rows, hit := d.loadRawStatusRowsLocked(canon)
		if !hit {
			return
		}
		for _, r := range rows {
			if r.title != "" && titles[r.id] == "" {
				titles[r.id] = r.title
			}
		}
	}
	for _, p := range desktopDBPaths {
		scan(p)
	}
	if strings.TrimSpace(cliDBPath) != "" {
		scan(cliDBPath)
	}
	for _, p := range additionalDBPaths {
		scan(p)
	}
	return titles
}

// MergeAGDerivedParentRows backfills missing parent edges from `trajectory_type = 22` derived
// conversation DBs without overwriting any existing non-empty parent_conversation_id.
func MergeAGDerivedParentRows(liveRows []AGRawTopologyRow, derivedParentByConv map[string]string) []AGRawTopologyRow {
	if len(derivedParentByConv) == 0 {
		return liveRows
	}
	indexByID := make(map[string]int, len(liveRows))
	merged := make([]AGRawTopologyRow, len(liveRows))
	copy(merged, liveRows)
	for i, row := range merged {
		if _, exists := indexByID[row.ConversationID]; !exists {
			indexByID[row.ConversationID] = i
		}
	}

	cids := make([]string, 0, len(derivedParentByConv))
	for cid := range derivedParentByConv {
		cids = append(cids, cid)
	}
	sort.Strings(cids)

	for _, cid := range cids {
		parentID := strings.TrimSpace(derivedParentByConv[cid])
		if parentID == "" || strings.EqualFold(parentID, cid) {
			continue
		}
		if idx, exists := indexByID[cid]; exists {
			if strings.TrimSpace(merged[idx].ParentConversationID) != "" {
				continue
			}
			merged[idx].ParentConversationID = parentID
			if merged[idx].NestingDepth < 1 {
				merged[idx].NestingDepth = 1
			}
			continue
		}
		indexByID[cid] = len(merged)
		merged = append(merged, AGRawTopologyRow{
			ConversationID:       cid,
			ParentConversationID: parentID,
			NestingDepth:         1,
		})
	}
	return merged
}

// DetectAGRunningAgents performs a stateless one-shot read-only query.
func DetectAGRunningAgents(desktopDBPath, cliDBPath string, desktopAlive, cliAlive bool, now time.Time) AGRunningAgentSummary {
	return NewAGRunningAgentDetector().Detect(desktopDBPath, cliDBPath, desktopAlive, cliAlive, now)
}

// LoadTopologyRows loads and deterministically merges raw conversation_summaries topology rows
// across desktop, CLI, and confirmed external databases using signature caching & SQLITE_BUSY fallback.
func (d *AGRunningAgentDetector) LoadTopologyRows(desktopDBPaths []string, cliDBPath string, additionalDBPaths []string) []AGRawTopologyRow {
	d.mu.Lock()
	defer d.mu.Unlock()

	seen := map[string]bool{}
	var ordered []string
	add := func(p string) {
		canon, ok := CanonicalizeAGPath(p)
		if !ok {
			return
		}
		k := AGPathKey(canon)
		if !seen[k] {
			seen[k] = true
			ordered = append(ordered, canon)
		}
	}
	for _, p := range desktopDBPaths {
		add(p)
	}
	if strings.TrimSpace(cliDBPath) != "" {
		add(cliDBPath)
	}
	for _, p := range additionalDBPaths {
		add(p)
	}

	var lists [][]AGRawTopologyRow
	for _, dbPath := range ordered {
		if rows, ok := d.loadRawTopologyRowsLocked(dbPath); ok {
			lists = append(lists, rows)
		}
	}
	return MergeAGRawTopologyRows(lists)
}

// LoadAGSwarmCoordinatorIDs checks regular symlink-free existence of `.system_generated/swarm/swarm.json`
// for candidate parent conversation IDs across all active brain directories without reading content.
func LoadAGSwarmCoordinatorIDs(brainDirs []string, liveRows []AGRawTopologyRow, persisted map[string]AGPersistedTopologyEntry) map[string]bool {
	candidates := map[string]bool{}
	for _, r := range liveRows {
		if p := strings.TrimSpace(r.ParentConversationID); p != "" {
			candidates[p] = true
		}
	}
	for _, p := range persisted {
		if par := strings.TrimSpace(p.ParentConversationID); par != "" {
			candidates[par] = true
		}
	}
	if len(candidates) == 0 || len(brainDirs) == 0 {
		return map[string]bool{}
	}

	out := map[string]bool{}
	for cid := range candidates {
		if !isValidAGConversationID(cid) {
			continue
		}
		for _, bDir := range brainDirs {
			if strings.TrimSpace(bDir) == "" {
				continue
			}
			marker := filepath.Join(bDir, cid, ".system_generated", "swarm", "swarm.json")
			if IsRegularFileSymlinkFree(marker) {
				out[cid] = true
				break
			}
		}
	}
	return out
}

// ParseSQLiteAGTimestamp parses timestamps such as `2026-11-28 07:34:08.83818+00:00`,
// RFC3339, or timezone-less SQLite `CURRENT_TIMESTAMP` strings.
func ParseSQLiteAGTimestamp(raw string) (time.Time, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, false
	}
	if len(trimmed) > 10 && trimmed[10] == ' ' {
		trimmed = trimmed[:10] + "T" + trimmed[11:]
	}
	if t, ok := ParseAGISO8601(trimmed); ok {
		return t, true
	}
	// Strip fractional seconds for fallback timezone-less SQLite timestamps.
	noFrac := trimmed
	if dotIdx := strings.IndexByte(noFrac, '.'); dotIdx >= 0 {
		end := dotIdx + 1
		for end < len(noFrac) && noFrac[end] >= '0' && noFrac[end] <= '9' {
			end++
		}
		noFrac = noFrac[:dotIdx] + noFrac[end:]
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02 15:04:05"} {
		if t, err := time.ParseInLocation(layout, noFrac, time.Local); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}
