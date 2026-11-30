package core

import (
	"context"
	"database/sql"
	"os"
	"sort"
	"strings"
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

// DetectAGRunningAgents queries local conversation_summaries.db SQLite databases
// strictly read-only to find running top-level agents and their active subagent counts.
func DetectAGRunningAgents(desktopDBPath, cliDBPath string, desktopAlive, cliAlive bool, now time.Time) AGRunningAgentSummary {
	var res AGRunningAgentSummary
	if desktopAlive && strings.TrimSpace(desktopDBPath) != "" {
		res.DesktopAgents = queryAGRunningAgents(desktopDBPath, AGAgentDesktop, now, 6*time.Hour)
	}
	if cliAlive && strings.TrimSpace(cliDBPath) != "" {
		res.CLIAgents = queryAGRunningAgents(cliDBPath, AGAgentCLI, now, 6*time.Hour)
	}
	return res
}

func queryAGRunningAgents(dbPath string, source AGRunningAgentSource, now time.Time, maxStale time.Duration) []AGRunningAgentInfo {
	info, err := os.Lstat(dbPath)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
		return nil
	}

	db, err := sql.Open("sqlite", sqliteReadOnlyURI(dbPath))
	if err != nil {
		return nil
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil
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
		return nil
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
	if len(collected) == 0 {
		return nil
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
	return out
}

// ParseSQLiteAGTimestamp parses timestamps such as `2026-11-28 07:34:08.83818+00:00` or RFC3339.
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
	return time.Time{}, false
}
