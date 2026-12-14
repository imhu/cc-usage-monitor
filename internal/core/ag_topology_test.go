package core

import (
	"database/sql"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestAGTopologyMergeFixtures(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "topology-merge-fixtures.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Version     int `json:"version"`
		DedupeCases []struct {
			Name     string                      `json:"name"`
			DBs      [][]AGRawTopologyRow        `json:"dbs"`
			Expected map[string]AGRawTopologyRow `json:"expected"`
		} `json:"dedupeCases"`
		ResolveCases []struct {
			Name                string                              `json:"name"`
			LiveRows            []AGRawTopologyRow                  `json:"liveRows"`
			SwarmCoordinatorIDs []string                            `json:"swarmCoordinatorIds"`
			Persisted           map[string]AGPersistedTopologyEntry `json:"persisted"`
			Expected            map[string]AGPersistedTopologyEntry `json:"expected"`
			ExpectedLiveOnly    map[string]AGPersistedTopologyEntry `json:"expectedLiveOnly"`
		} `json:"resolveCases"`
		MirrorCases []struct {
			Name     string                              `json:"name"`
			Local    map[string]AGPersistedTopologyEntry `json:"local"`
			Mirror   map[string]AGPersistedTopologyEntry `json:"mirror"`
			Expected map[string]AGPersistedTopologyEntry `json:"expected"`
		} `json:"mirrorCases"`
	}
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}

	for _, dc := range fx.DedupeCases {
		t.Run("dedupe/"+dc.Name, func(t *testing.T) {
			got := MergeAGRawTopologyRows(dc.DBs)
			if len(got) != len(dc.Expected) {
				t.Fatalf("len(got)=%d want=%d (%+v)", len(got), len(dc.Expected), got)
			}
			for _, g := range got {
				want, ok := dc.Expected[g.ConversationID]
				if !ok {
					t.Fatalf("unexpected cid %q", g.ConversationID)
				}
				if g.ParentConversationID != want.ParentConversationID ||
					g.AgentName != want.AgentName ||
					g.NestingDepth != want.NestingDepth {
					t.Fatalf("cid %q got=%+v want=%+v", g.ConversationID, g, want)
				}
			}
		})
	}

	for _, rc := range fx.ResolveCases {
		t.Run("resolve/"+rc.Name, func(t *testing.T) {
			swarm := make(map[string]bool, len(rc.SwarmCoordinatorIDs))
			for _, id := range rc.SwarmCoordinatorIDs {
				swarm[id] = true
			}
			nodes, persisted := ResolveMergedAGTopology(rc.LiveRows, swarm, rc.Persisted)
			for cid, want := range rc.Expected {
				gotP, ok := persisted[cid]
				if !ok {
					t.Fatalf("missing persisted[%q]", cid)
				}
				if gotP != want {
					t.Fatalf("persisted[%q] = %+v, want %+v", cid, gotP, want)
				}
				gotN, okN := nodes[cid]
				if !okN {
					t.Fatalf("missing nodes[%q]", cid)
				}
				if gotN.ParentConversationID != want.ParentConversationID ||
					gotN.RootConversationID != want.RootConversationID ||
					gotN.NestingDepth != want.NestingDepth ||
					gotN.Mode != want.Mode ||
					gotN.IsBuiltinSubagent != want.IsBuiltinSubagent {
					t.Fatalf("nodes[%q] = %+v, want %+v", cid, gotN, want)
				}
			}
			if _, ok := persisted["solo-root"]; ok {
				t.Fatalf("expected solo-root omitted from persisted, got %+v", persisted["solo-root"])
			}
			for cid, want := range rc.ExpectedLiveOnly {
				gotN, ok := nodes[cid]
				if !ok {
					t.Fatalf("missing expectedLiveOnly nodes[%q]", cid)
				}
				if gotN.RootConversationID != want.RootConversationID ||
					gotN.Mode != want.Mode ||
					gotN.NestingDepth != want.NestingDepth {
					t.Fatalf("liveOnly nodes[%q] = %+v, want %+v", cid, gotN, want)
				}
			}
		})
	}

	for _, mc := range fx.MirrorCases {
		t.Run("mirror/"+mc.Name, func(t *testing.T) {
			got := MergeAGMirrorTopology(mc.Local, mc.Mirror)
			if len(got) != len(mc.Expected) {
				t.Fatalf("len(got)=%d want=%d (%+v)", len(got), len(mc.Expected), got)
			}
			for cid, want := range mc.Expected {
				if g, ok := got[cid]; !ok || g != want {
					t.Fatalf("mirror[%q] = %+v (ok=%v), want %+v", cid, g, ok, want)
				}
			}
		})
	}
}

func TestAGTopologyStoreFutureVersionAndLossyDecode(t *testing.T) {
	tmp := t.TempDir()
	p := filepath.Join(tmp, "usage-monitor-topology-v1.json")
	futureRaw := `{"version":2,"updatedAt":"2026-12-14T00:00:00Z","conversations":{"c1":{"rootConversationId":"r1","nestingDepth":1,"mode":"swarm"}}}`
	_ = os.WriteFile(p, []byte(futureRaw), 0o600)

	st := NewAGTopologyStore(p)
	if !st.IsReadOnlyFutureVersion() {
		t.Fatal("expected readOnlyFutureVersion = true for v2")
	}
	st.MergeAndPersist([]AGRawTopologyRow{{ConversationID: "x1", ParentConversationID: "r1", NestingDepth: 1}}, nil, time.Now(), true)
	after, _ := os.ReadFile(p)
	if string(after) != futureRaw {
		t.Fatal("futureVersion topology store must not be overwritten")
	}

	// Lossy v1 decode: keep valid entries and skip invalid ones.
	lossyPath := filepath.Join(tmp, "lossy.json")
	lossyRaw := `{"version":1,"updatedAt":"2026-12-14T00:00:00Z","conversations":{"bad":{"rootConversationId":"","nestingDepth":-1},"good":{"parentConversationId":"r1","rootConversationId":"r1","nestingDepth":1,"mode":"teamwork"}}}`
	_ = os.WriteFile(lossyPath, []byte(lossyRaw), 0o600)
	st2 := NewAGTopologyStore(lossyPath)
	snap := st2.Snapshot()
	if len(snap) != 1 || snap["good"].Mode != AGCollabTeamwork {
		t.Fatalf("unexpected lossy snapshot: %+v", snap)
	}
}

func TestAGToolActivityAndModelSourceBreakdown(t *testing.T) {
	tmp := t.TempDir()
	brain := filepath.Join(tmp, "brain")
	now := time.Now().UTC().Truncate(time.Second)

	writeConv := func(cid string, lines string) {
		dir := filepath.Join(brain, cid, ".system_generated", "logs")
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, "transcript.jsonl"), []byte(lines), 0o644)
	}

	writeConv("root-1", ""+
		`{"created_at":"`+now.Add(-5*time.Minute).Format(time.RFC3339)+`","model":"gemini-4-neon-xhigh","input_tokens":1000,"cache_read_tokens":2000,"output_tokens":200,"tool_calls":["read_file",{"name":"edit_file"},{"function":{"name":"run_command"}}]}`+"\n"+
		`{"created_at":"`+now.Add(-2*time.Minute).Format(time.RFC3339)+`","tool_calls":[{"function":{"name":"view_file"}}]}`+"\n")
	writeConv("sub-1", `{"created_at":"`+now.Add(-3*time.Minute).Format(time.RFC3339)+`","model":"gemini-4-carbon-high","input_tokens":500,"cache_read_tokens":1000,"output_tokens":100}`+"\n")

	idx := NewAGTranscriptIndex(brain)
	recs, _ := idx.Refresh()
	tools := idx.ToolActivitySnapshot(now)
	ta, ok := tools["root-1"]
	if !ok || ta.LatestToolName != "view_file" || ta.Recent1hEditCount != 1 || ta.Recent1hCommandCount != 1 || ta.Recent1hReadCount != 2 {
		t.Fatalf("unexpected tool activity for root-1: %+v (ok=%v)", ta, ok)
	}

	topology := map[string]AGTopologyNode{
		"sub-1": {ConversationID: "sub-1", ParentConversationID: "root-1", RootConversationID: "root-1", NestingDepth: 1, Mode: AGCollabSwarm},
	}
	activities := BuildAGSessionActivities(recs, topology, tools, nil, now)
	act, ok := activities["root-1"]
	if !ok || act.ChildSummary == nil || !act.ChildSummary.HasModelDrift || act.ChildSummary.Mode != AGCollabSwarm {
		t.Fatalf("expected child model drift under root-1, got %+v (ok=%v)", act, ok)
	}

	// Check ModelSourceBreakdown on summarizeAGByModelWithTopology
	recsSameModel := []AGTranscriptRecord{
		{Timestamp: now, ConversationID: "solo-a", Model: "gemini-4-neon-xhigh", InputTokens: 1000, OutputTokens: 100},
		{Timestamp: now, ConversationID: "tw-b", Model: "gemini-4-neon-xhigh", InputTokens: 3000, OutputTokens: 300},
	}
	topoSame := map[string]AGTopologyNode{
		"tw-b": {ConversationID: "tw-b", ParentConversationID: "root-tw", RootConversationID: "root-tw", Mode: AGCollabTeamwork},
	}
	mods := summarizeAGByModelWithTopology(recsSameModel, topoSame)
	if len(mods) != 1 || !mods[0].HasNonSoloSources() || len(mods[0].SourceBreakdown) != 2 {
		t.Fatalf("expected 2 sources in breakdown, got %+v", mods)
	}
	if mods[0].SourceBreakdown[0].Mode != AGCollabTeamwork || math.Abs(mods[0].SourceBreakdown[0].Share-0.75) > 1e-3 {
		t.Fatalf("expected 75%% Teamwork first, got %+v", mods[0].SourceBreakdown)
	}
}

func TestAGRunningAgentDetectorTopologyAndSwarmMarker(t *testing.T) {
	tmp := t.TempDir()
	brain := filepath.Join(tmp, "brain")
	dbPath := filepath.Join(tmp, "conversation_summaries.db")

	// DB WITHOUT agent_name column tests PRAGMA table_info schema compatibility.
	rw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	_, err = rw.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id TEXT PRIMARY KEY,
			nesting_depth INTEGER,
			parent_conversation_id TEXT
		);
		INSERT INTO conversation_summaries VALUES
		('root-sw', 0, ''),
		('worker-1', 1, 'root-sw');
	`)
	rw.Close()
	if err != nil {
		t.Fatal(err)
	}

	swarmMarker := filepath.Join(brain, "root-sw", ".system_generated", "swarm", "swarm.json")
	_ = os.MkdirAll(filepath.Dir(swarmMarker), 0o755)
	_ = os.WriteFile(swarmMarker, []byte(`{"not":"read"}`), 0o644)

	det := NewAGRunningAgentDetector()
	rows := det.LoadTopologyRows([]string{dbPath}, "", nil)
	if len(rows) != 2 {
		t.Fatalf("expected 2 topology rows without agent_name column, got %+v", rows)
	}
	// Second call hits signature cache cleanly.
	rows2 := det.LoadTopologyRows([]string{dbPath}, "", nil)
	if len(rows2) != 2 {
		t.Fatalf("expected cached 2 topology rows, got %+v", rows2)
	}

	swIDs := LoadAGSwarmCoordinatorIDs([]string{brain}, rows, nil)
	if !swIDs["root-sw"] {
		t.Fatalf("expected root-sw in swarmCoordinatorIDs, got %+v", swIDs)
	}
	nodes, _ := ResolveMergedAGTopology(rows, swIDs, nil)
	if nodes["worker-1"].Mode != AGCollabSwarm {
		t.Fatalf("expected worker-1 classified as swarm, got %+v", nodes["worker-1"])
	}
}

func TestAGPluginReloadCLIAndCollapsedPeakPref(t *testing.T) {
	calls := []string{}
	noopSleep := func(time.Duration) {}

	// 1. Fresh install -> direct enable
	r1 := reloadAGPluginViaCLIWithRunner("/bin/agy", "antigravity-usage-monitor", false, time.Second, func(_ string, args []string, _ time.Duration) agCLIExecResult {
		calls = append(calls, strings.Join(args, " "))
		return agCLIExecResult{ExitCode: 0}
	}, noopSleep)
	if r1.Kind != AGPluginEnabled || len(calls) != 1 || calls[0] != "plugin enable antigravity-usage-monitor" {
		t.Fatalf("unexpected fresh install reload: %+v calls=%v", r1, calls)
	}

	// 2. Existing disabled -> skippedDisabled (never toggles)
	r2 := reloadAGPluginViaCLIWithRunner("/bin/agy", "antigravity-usage-monitor", true, time.Second, func(_ string, args []string, _ time.Duration) agCLIExecResult {
		return agCLIExecResult{ExitCode: 0, Stdout: `[{"name":"antigravity-usage-monitor","enabled":false}]`}
	}, noopSleep)
	if r2.Kind != AGPluginSkippedDisabled {
		t.Fatalf("expected AGPluginSkippedDisabled, got %+v", r2)
	}

	// 3. Existing enabled, enable succeeds on retry
	attempt := 0
	r3 := reloadAGPluginViaCLIWithRunner("/bin/agy", "antigravity-usage-monitor", true, time.Second, func(_ string, args []string, _ time.Duration) agCLIExecResult {
		switch args[1] {
		case "list":
			return agCLIExecResult{ExitCode: 0, Stdout: `[{"name":"antigravity-usage-monitor","enabled":true}]`}
		case "disable":
			return agCLIExecResult{ExitCode: 0}
		case "enable":
			attempt++
			if attempt == 1 {
				return agCLIExecResult{ExitCode: 1, Stderr: "busy"}
			}
			return agCLIExecResult{ExitCode: 0}
		}
		return agCLIExecResult{ExitCode: 1}
	}, noopSleep)
	if r3.Kind != AGPluginReloaded || attempt != 2 {
		t.Fatalf("expected retry reload success, got %+v attempt=%d", r3, attempt)
	}

	// 4. SyncAGPluginCollapsedPeakPref preserves existing fields and respects futureVersion
	tmp := t.TempDir()
	d1 := filepath.Join(tmp, "p1")
	_ = os.MkdirAll(d1, 0o755)
	_ = os.WriteFile(filepath.Join(d1, "preferences.json"), []byte(`{"version":1,"currency":"CNY","showCollapsedPeakCost":true}`), 0o600)
	SyncAGPluginCollapsedPeakPref([]string{d1}, false, time.Now())
	rawPref, _ := os.ReadFile(filepath.Join(d1, "preferences.json"))
	var doc map[string]any
	if err := json.Unmarshal(rawPref, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["currency"] != "CNY" || doc["showCollapsedPeakCost"] != false {
		t.Fatalf("unexpected synced plugin preferences.json: %s", string(rawPref))
	}

	// Future v2 plugin preferences.json untouched
	d2 := filepath.Join(tmp, "p2")
	_ = os.MkdirAll(d2, 0o755)
	v2Raw := `{"version":2,"showCollapsedPeakCost":true}`
	_ = os.WriteFile(filepath.Join(d2, "preferences.json"), []byte(v2Raw), 0o600)
	SyncAGPluginCollapsedPeakPref([]string{d2}, false, time.Now())
	afterV2, _ := os.ReadFile(filepath.Join(d2, "preferences.json"))
	if string(afterV2) != v2Raw {
		t.Fatal("v2 plugin preferences.json must not be modified")
	}
}
