package core

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

type AGRunningAgentSource string

const (
	AGAgentDesktop AGRunningAgentSource = "desktop"
	AGAgentCLI     AGRunningAgentSource = "cli"
)

type AGRunningAgentInfo struct {
	ID             string
	Title          string
	Source         AGRunningAgentSource
	SubagentCount  int
	LastModifiedAt *time.Time
}

type AGRunningAgentSummary struct {
	DesktopAgents []AGRunningAgentInfo
	CLIAgents     []AGRunningAgentInfo
}

func (s AGRunningAgentSummary) DesktopCount() int { return len(s.DesktopAgents) }
func (s AGRunningAgentSummary) CLICount() int     { return len(s.CLIAgents) }
func (s AGRunningAgentSummary) TotalCount() int   { return len(s.DesktopAgents) + len(s.CLIAgents) }

func (s AGRunningAgentSummary) AllAgents() []AGRunningAgentInfo {
	all := make([]AGRunningAgentInfo, 0, s.TotalCount())
	all = append(all, s.DesktopAgents...)
	all = append(all, s.CLIAgents...)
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

// AGRunningAgentDetector queries desktop and CLI conversation_summaries.db strictly read-only
// and caches the previous snapshot per source so transient SQLITE_BUSY contention does not flicker to 0.
type AGRunningAgentDetector struct {
	mu                sync.Mutex
	lastDesktopAgents []AGRunningAgentInfo
	lastCLIAgents     []AGRunningAgentInfo
}

func NewAGRunningAgentDetector() *AGRunningAgentDetector {
	return &AGRunningAgentDetector{}
}

func (d *AGRunningAgentDetector) Detect(desktopDBPath, cliDBPath string, desktopAlive, cliAlive bool, now time.Time) AGRunningAgentSummary {
	var desktop, cli []AGRunningAgentInfo

	if !desktopAlive || strings.TrimSpace(desktopDBPath) == "" {
		d.mu.Lock()
		d.lastDesktopAgents = nil
		d.mu.Unlock()
	} else {
		list, ok := queryAGRunningAgents(desktopDBPath, AGAgentDesktop, now, 6*time.Hour)
		d.mu.Lock()
		if ok {
			d.lastDesktopAgents = list
			desktop = list
		} else {
			desktop = d.lastDesktopAgents
		}
		d.mu.Unlock()
	}

	if !cliAlive || strings.TrimSpace(cliDBPath) == "" {
		d.mu.Lock()
		d.lastCLIAgents = nil
		d.mu.Unlock()
	} else {
		list, ok := queryAGRunningAgents(cliDBPath, AGAgentCLI, now, 6*time.Hour)
		d.mu.Lock()
		if ok {
			d.lastCLIAgents = list
			cli = list
		} else {
			cli = d.lastCLIAgents
		}
		d.mu.Unlock()
	}

	return AGRunningAgentSummary{
		DesktopAgents: desktop,
		CLIAgents:     cli,
	}
}

// DetectAGRunningAgents performs a stateless one-shot read-only query.
func DetectAGRunningAgents(desktopDBPath, cliDBPath string, desktopAlive, cliAlive bool, now time.Time) AGRunningAgentSummary {
	return NewAGRunningAgentDetector().Detect(desktopDBPath, cliDBPath, desktopAlive, cliAlive, now)
}

func queryAGRunningAgents(dbPath string, source AGRunningAgentSource, now time.Time, maxStale time.Duration) ([]AGRunningAgentInfo, bool) {
	info, err := os.Lstat(dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, true
		}
		return nil, false
	}
	if info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
		return nil, true
	}

	db, err := sql.Open("sqlite", sqliteReadOnlyURI(dbPath))
	if err != nil {
		return nil, false
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, false
	}
	defer tx.Rollback()

	const query = `
		SELECT conversation_id, title, nesting_depth, COALESCE(parent_conversation_id, ''), COALESCE(last_modified_time, '')
		FROM conversation_summaries
		WHERE status = 'CASCADE_RUN_STATUS_RUNNING' AND killed = 0
		ORDER BY last_modified_time DESC
	`
	rows, err := tx.Query(query)
	if err != nil {
		return nil, false
	}
	defer rows.Close()

	type rawRow struct {
		id       string
		title    string
		depth    int
		parentID string
		modAt    *time.Time
	}

	cutoff := now.Add(-maxStale)
	var collected []rawRow

	for rows.Next() {
		var id, title, parentID, rawTime string
		var depth int
		if err := rows.Scan(&id, &title, &depth, &parentID, &rawTime); err != nil {
			continue
		}
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		var modPtr *time.Time
		if ts, ok := ParseSQLiteAGTimestamp(rawTime); ok {
			if ts.Before(cutoff) {
				continue
			}
			modPtr = &ts
		}
		collected = append(collected, rawRow{
			id:       id,
			title:    strings.TrimSpace(title),
			depth:    depth,
			parentID: strings.TrimSpace(parentID),
			modAt:    modPtr,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, false
	}
	if len(collected) == 0 {
		return nil, true
	}

	var topLevel []rawRow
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
			SubagentCount:  subagentCounts[r.id],
			LastModifiedAt: r.modAt,
		})
	}
	return out, true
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
