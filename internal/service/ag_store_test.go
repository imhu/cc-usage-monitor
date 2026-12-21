package service

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ccmonitor/internal/core"
)

func TestAGCaptureSnapshotStampsTimestamp(t *testing.T) {
	tmp := t.TempDir()
	snapPath := filepath.Join(tmp, "usage-monitor-snapshot.json")
	payload := `{"plan_tier":"Ultra","email":"u@example.com","quota":{"gemini-5h":{"remaining_fraction":0.75,"reset_in_seconds":7200}}}`

	stamped := stampAGSnapshotTimestamp([]byte(payload), time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC))
	if err := os.WriteFile(snapPath, stamped, 0o644); err != nil {
		t.Fatal(err)
	}
	loaded := core.LoadAGSnapshot(snapPath)
	if loaded == nil || loaded.PlanTier != "Ultra" || loaded.Email != "u@example.com" {
		t.Fatalf("unexpected loaded snapshot: %+v", loaded)
	}
	if loaded.CapturedTime() == nil || loaded.CapturedTime().Year() != 2026 {
		t.Fatalf("expected stamped _captured_at, got %+v", loaded.CapturedTime())
	}
}

func TestStoreAntigravityRefreshAndSwitchProvider(t *testing.T) {
	tmp := t.TempDir()
	brainDir := filepath.Join(tmp, "brain")
	cliDir := filepath.Join(tmp, "ag-cli")
	logsDir := filepath.Join(brainDir, "conv-1", ".system_generated", "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cliDir, 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	rec := `{"created_at":"` + now.Add(-2*time.Minute).Format(time.RFC3339) + `","model":"gemini-4-neon-xhigh","input_tokens":100000,"cache_read_tokens":400000,"output_tokens":10000}` + "\n"
	if err := os.WriteFile(filepath.Join(logsDir, "transcript.jsonl"), []byte(rec), 0o644); err != nil {
		t.Fatal(err)
	}

	snapJSON := `{"plan_tier":"Pro","email":"ag@example.com","quota":{"gemini-5h":{"remaining_fraction":0.6,"reset_in_seconds":3600},"gemini-weekly":{"remaining_fraction":0.6,"reset_in_seconds":345600}},"_captured_at":"` + now.Format(time.RFC3339) + `"}`
	if err := os.WriteFile(filepath.Join(cliDir, "usage-monitor-snapshot.json"), []byte(snapJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	prefs := core.DefaultPreferences()
	prefs.AGOfficialEnabled = false
	prefs.AGBrainDir = brainDir
	prefs.AGCLIConfigDir = cliDir

	s := &Store{
		dataDir:                 tmp,
		prefsPath:               filepath.Join(tmp, "prefs.json"),
		indexPath:               filepath.Join(tmp, "index.gob"),
		statePath:               filepath.Join(tmp, "state.json"),
		prefs:                   prefs,
		index:                   core.NewUsageIndex(),
		pstate:                  persistedState{Budget: core.NewRequestBudget(now)},
		agCredScopePathOverride: filepath.Join(tmp, "credential-user-scope"),
	}

	s.SetActiveProvider(core.ProviderAntigravity)
	s.RefreshAntigravity(false)

	st := s.ViewState()
	if st.Prefs.ActiveProvider != core.ProviderAntigravity {
		t.Fatalf("expected active provider antigravity, got %v", st.Prefs.ActiveProvider)
	}
	if !st.AG.OfficialReport.HasSnapshot() || st.AG.OfficialReport.PrimaryFiveHour == nil || st.AG.OfficialReport.PrimaryFiveHour.UsedPercentInt() != 40 {
		t.Fatalf("expected AG 5h=40%%, got %+v", st.AG.OfficialReport)
	}
	if st.AG.LocalReport.Today.RequestCount != 1 || st.AG.LocalReport.Today.CacheReadTokens != 400000 {
		t.Fatalf("expected AG local record parsed, got %+v", st.AG.LocalReport.Today)
	}
	if st.Prefs.AGSavedFullWeekCostUSD <= 0 || st.Prefs.AGSavedFullWeekTokens <= 0 {
		t.Fatalf("expected persisted full-week basis when weekly >= 10%%, got cost=%v tokens=%d",
			st.Prefs.AGSavedFullWeekCostUSD, st.Prefs.AGSavedFullWeekTokens)
	}

	s.InstallAGBridge()
	st = s.ViewState()
	if !st.AG.BridgeStatus.IsInstalled() {
		t.Fatalf("expected AG bridge installed, got %+v", st.AG.BridgeStatus)
	}
	s.UninstallAGBridge()
	st = s.ViewState()
	if st.AG.BridgeStatus.IsInstalled() {
		t.Fatalf("expected AG bridge uninstalled, got %+v", st.AG.BridgeStatus)
	}
}

func TestShouldProbeExitByProvider(t *testing.T) {
	tmp := t.TempDir()
	emptyClaudeDir := filepath.Join(tmp, "claude-empty")
	prefs := core.DefaultPreferences()
	prefs.ClaudeConfigDir = emptyClaudeDir
	prefs.ActiveProvider = core.ProviderClaude

	s := &Store{
		dataDir:   tmp,
		prefsPath: filepath.Join(tmp, "prefs.json"),
		indexPath: filepath.Join(tmp, "index.gob"),
		statePath: filepath.Join(tmp, "state.json"),
		prefs:     prefs,
		index:     core.NewUsageIndex(),
		pstate:    persistedState{Budget: core.NewRequestBudget(time.Now())},
	}

	if s.shouldProbeExit() {
		t.Fatal("expected shouldProbeExit=false when Claude is active without credentials")
	}

	s.SetActiveProvider(core.ProviderAntigravity)
	if !s.shouldProbeExit() {
		t.Fatal("expected shouldProbeExit=true when Antigravity is active even without Claude credentials")
	}
	if s.exitPlace != nil {
		t.Fatalf("expected offline SetActiveProvider not to probe exit when ctx is nil, got %+v", s.exitPlace)
	}
}

func TestMain(m *testing.M) {
	if os.Getenv("GO_WANT_AG_CAPTURE_HELPER") == "1" {
		for i := 0; i < len(os.Args)-1; i++ {
			if os.Args[i] == "--ag-capture-snapshot" {
				if err := RunAGCaptureSnapshot(os.Args[i+1], ""); err != nil {
					os.Exit(1)
				}
				os.Exit(0)
			}
		}
		os.Exit(2)
	}
	os.Exit(m.Run())
}

func TestAGCaptureScriptViaGoCmdExec(t *testing.T) {
	tmp := t.TempDir()
	spacedDir := filepath.Join(tmp, "ag-测试 空间")
	if err := os.MkdirAll(spacedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	snapPath := filepath.Join(spacedDir, "probe.json")
	scriptPath := filepath.Join(spacedDir, "probe.cmd")
	inst := core.AGBridgeInstaller{CaptureExePath: exe}
	if err := inst.WriteCaptureScript(scriptPath, snapPath, ""); err != nil {
		t.Fatalf("WriteCaptureScript failed: %v", err)
	}

	cmd := exec.Command("cmd", "/c", scriptPath)
	cmd.Env = append(os.Environ(), "GO_WANT_AG_CAPTURE_HELPER=1")
	cmd.Stdin = strings.NewReader(`{"plan_tier":"Pro","quota":{"gemini-5h":{"remaining_fraction":0.75,"reset_in_seconds":3600}}}`)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cmd /c script failed: %v\noutput: %s", err, string(out))
	}
	snap := core.LoadAGSnapshot(snapPath)
	if snap == nil || snap.PlanTier != "Pro" || snap.CapturedTime() == nil || len(snap.Quota) != 1 {
		t.Fatalf("unexpected captured snapshot: %+v", snap)
	}
}

func TestMergeAGSnapshotsPreservesRealContextOverEmptyProbe(t *testing.T) {
	prevPct := 34.0
	prevIn := int64(340000)
	prevSize := int64(1_048_576)
	prev := &core.AGStatusLineSnapshot{
		PlanTier: "Google AI Pro",
		ContextWindow: &core.AGStatusLineContextWindow{
			TotalInputTokens:  &prevIn,
			ContextWindowSize: &prevSize,
			UsedPercentage:    &prevPct,
		},
	}

	zeroPct := 0.0
	zeroTok := int64(0)
	captured := &core.AGStatusLineSnapshot{
		AgentState: "initializing",
		ContextWindow: &core.AGStatusLineContextWindow{
			TotalInputTokens:  &zeroTok,
			TotalOutputTokens: &zeroTok,
			ContextWindowSize: &prevSize,
			UsedPercentage:    &zeroPct,
		},
	}

	merged := mergeAGSnapshots(captured, prev, time.Date(2026, 11, 24, 14, 30, 0, 0, time.UTC))
	if merged.ContextWindow == nil || merged.ContextWindow.UsedPercentage == nil || *merged.ContextWindow.UsedPercentage != 34.0 {
		t.Fatalf("expected prev ContextWindow (34%%) preserved, got %+v", merged.ContextWindow)
	}
	if merged.PlanTier != "Google AI Pro" {
		t.Fatalf("expected PlanTier preserved, got %q", merged.PlanTier)
	}
}

func TestBuildAGProbeSettingsMergesUserFields(t *testing.T) {
	tmp := t.TempDir()
	userSettings := filepath.Join(tmp, "settings.json")
	orig := `{"model":"Gemini 4 Neon (High)","trustedWorkspaces":["D:\\work"],"statusLine":{"command":"old.cmd"}}`
	if err := os.WriteFile(userSettings, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	b, err := buildAGProbeSettings(userSettings, `C:\tmp\probe.cmd`)
	if err != nil {
		t.Fatalf("buildAGProbeSettings failed: %v", err)
	}
	s := string(b)
	if !strings.Contains(s, `"Gemini 4 Neon (High)"`) || !strings.Contains(s, `"trustedWorkspaces"`) {
		t.Fatalf("expected user settings fields preserved, got: %s", s)
	}
	if !strings.Contains(s, `probe.cmd`) || strings.Contains(s, `old.cmd`) {
		t.Fatalf("expected statusLine replaced with probe.cmd, got: %s", s)
	}

	// Missing or invalid user settings falls back cleanly
	b2, err := buildAGProbeSettings(filepath.Join(tmp, "missing.json"), `C:\tmp\probe2.cmd`)
	if err != nil || !strings.Contains(string(b2), `probe2.cmd`) {
		t.Fatalf("expected clean fallback for missing file, err=%v out=%s", err, string(b2))
	}
}

func TestMergeAGSnapshotsDoesNotCarryOverAcrossAccounts(t *testing.T) {
	prevPct := 42.0
	prevIn := int64(420000)
	prevCost := 1.25
	prev := &core.AGStatusLineSnapshot{
		Email:             "alice@gmail.com",
		PlanTier:          "Google AI Ultra",
		ConversationID:    "conv-alice",
		ConversationTitle: "Alice Chat",
		Model:             &core.AGStatusLineModelInfo{ID: "m1", DisplayName: "Model 1"},
		Version:           "1.5.14",
		ContextWindow: &core.AGStatusLineContextWindow{
			TotalInputTokens: &prevIn,
			UsedPercentage:   &prevPct,
		},
		Cost: &core.AGStatusLineCostInfo{TotalUSD: &prevCost},
	}

	captured := &core.AGStatusLineSnapshot{
		Email:      "Bob@gmail.com",
		AgentState: "idle",
		Quota: map[string]core.AGStatusLineQuotaBucket{
			"gemini-5h": {RemainingFraction: func() *float64 { v := 0.9; return &v }()},
		},
	}

	merged := mergeAGSnapshots(captured, prev, time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC))
	if merged.Email != "Bob@gmail.com" {
		t.Fatalf("expected Bob email, got %q", merged.Email)
	}
	if merged.PlanTier != "" || merged.ConversationID != "" || merged.ConversationTitle != "" ||
		merged.Model != nil || merged.Version != "" || merged.ContextWindow != nil || merged.Cost != nil {
		t.Fatalf("expected no stale fields carried over across accounts, got %+v", merged)
	}
}

func TestStoreAntigravityAccountSwitchIsolatesLocalStatsAndWeeklyBasis(t *testing.T) {
	tmp := t.TempDir()
	brainDir := filepath.Join(tmp, "brain")
	cliDir := filepath.Join(tmp, "ag-cli")
	logsDir := filepath.Join(brainDir, "conv-shared", ".system_generated", "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cliDir, 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	aliceTs := now.Add(-10 * time.Minute)
	recAlice := `{"created_at":"` + aliceTs.Format(time.RFC3339) + `","model":"gemini-4-neon-xhigh","input_tokens":100000,"cache_read_tokens":400000,"output_tokens":10000}` + "\n"
	transcriptPath := filepath.Join(logsDir, "transcript.jsonl")
	if err := os.WriteFile(transcriptPath, []byte(recAlice), 0o644); err != nil {
		t.Fatal(err)
	}

	snapPath := filepath.Join(cliDir, "usage-monitor-snapshot.json")
	snapAlice := `{"plan_tier":"Ultra","email":"alice@gmail.com","quota":{"gemini-5h":{"remaining_fraction":0.7,"reset_in_seconds":3600},"gemini-weekly":{"remaining_fraction":0.5,"reset_in_seconds":345600}},"_captured_at":"` + aliceTs.Add(time.Minute).Format(time.RFC3339) + `"}`
	if err := os.WriteFile(snapPath, []byte(snapAlice), 0o644); err != nil {
		t.Fatal(err)
	}

	prefs := core.DefaultPreferences()
	prefs.AGOfficialEnabled = false
	prefs.AGBrainDir = brainDir
	prefs.AGCLIConfigDir = cliDir

	s := &Store{
		dataDir:                 tmp,
		prefsPath:               filepath.Join(tmp, "prefs.json"),
		indexPath:               filepath.Join(tmp, "index.gob"),
		statePath:               filepath.Join(tmp, "state.json"),
		prefs:                   prefs,
		index:                   core.NewUsageIndex(),
		pstate:                  persistedState{Budget: core.NewRequestBudget(now)},
		agCredScopePathOverride: filepath.Join(tmp, "credential-user-scope"),
	}

	// 1. Refresh under Alice: sees Alice's record & saves Alice's full-week basis.
	s.RefreshAntigravity(false)
	st := s.ViewState()
	if st.AG.LocalReport.Today.RequestCount != 1 || st.AG.SavedFullWeekCostUSD <= 0 {
		t.Fatalf("expected Alice 1 request and SavedFullWeekCostUSD > 0, got req=%d cost=%v",
			st.AG.LocalReport.Today.RequestCount, st.AG.SavedFullWeekCostUSD)
	}
	if st.AG.HasMultipleAccounts || st.AG.LocalAccountFiltered {
		t.Fatalf("expected single account unfiltered initially, got multi=%v filt=%v",
			st.AG.HasMultipleAccounts, st.AG.LocalAccountFiltered)
	}
	aliceSavedWeek := st.AG.SavedFullWeekCostUSD

	// Adjust Alice's timeline start earlier than aliceTs so Alice retains her record after Bob switch is recorded.
	s.mu.Lock()
	s.agLastAlertKey = "gemini-5h:pace"
	syncedTok := int64(510000)
	s.agLastSyncedTokens = &syncedTok
	s.pstate.AGTimeline.Segments[0].Start = aliceTs.Add(-5 * time.Minute)
	s.mu.Unlock()

	// 2. Switch snapshot to Bob (0.02 weekly used -> below 10%, must NOT inherit Alice's basis).
	bobSwitchTs := now.Add(-1 * time.Minute)
	snapBob := `{"plan_tier":"Pro","email":"bob@gmail.com","quota":{"gemini-5h":{"remaining_fraction":1.0,"reset_in_seconds":3600},"gemini-weekly":{"remaining_fraction":0.98,"reset_in_seconds":345600}},"_captured_at":"` + bobSwitchTs.Format(time.RFC3339) + `"}`
	if err := os.WriteFile(snapPath, []byte(snapBob), 0o644); err != nil {
		t.Fatal(err)
	}
	s.RefreshAntigravity(false)

	st = s.ViewState()
	if !st.AG.HasMultipleAccounts || !st.AG.LocalAccountFiltered {
		t.Fatalf("expected HasMultipleAccounts=true & LocalAccountFiltered=true, got %+v", st.AG)
	}
	if st.AG.LocalReport.Today.RequestCount != 0 || st.AG.LocalReport.Week.EstimatedCostUSD != 0 {
		t.Fatalf("expected Bob initial local usage isolated to 0, got req=%d cost=%v",
			st.AG.LocalReport.Today.RequestCount, st.AG.LocalReport.Week.EstimatedCostUSD)
	}
	if st.AG.SavedFullWeekCostUSD != 0 || st.Prefs.AGSavedFullWeekCostUSD != 0 {
		t.Fatalf("expected Bob SavedFullWeekCostUSD=0 (no leak from Alice), got view=%v prefs=%v",
			st.AG.SavedFullWeekCostUSD, st.Prefs.AGSavedFullWeekCostUSD)
	}
	s.mu.RLock()
	if s.agLastAlertKey != "" {
		s.mu.RUnlock()
		t.Fatalf("expected alert key cleared on account switch, got %q", s.agLastAlertKey)
	}
	s.mu.RUnlock()

	// 3. Append a new turn inside the SAME shared conversation while Bob is active.
	recBob := `{"created_at":"` + now.Add(-10*time.Second).Format(time.RFC3339) + `","model":"gemini-4-neon-xhigh","input_tokens":50000,"cache_read_tokens":0,"output_tokens":5000}` + "\n"
	if err := os.WriteFile(transcriptPath, []byte(recAlice+recBob), 0o644); err != nil {
		t.Fatal(err)
	}
	s.RefreshAntigravityLocal()
	st = s.ViewState()
	if st.AG.LocalReport.Today.RequestCount != 1 || st.AG.LocalReport.Today.OutputTokens != 5000 {
		t.Fatalf("expected Bob to see only Bob's 1 turn (5000 out), got req=%d out=%d",
			st.AG.LocalReport.Today.RequestCount, st.AG.LocalReport.Today.OutputTokens)
	}

	// 4. Toggling AGSpendAllAccounts shows both turns; switching back restores Bob isolation;
	// switching snapshot back to Alice restores Alice's record and Alice's saved full-week basis.
	s.UpdatePrefs(func(p *core.Preferences) { p.AGSpendAllAccounts = true })
	s.RefreshAntigravityLocal()
	st = s.ViewState()
	if st.AG.LocalAccountFiltered || st.AG.LocalReport.Today.RequestCount != 2 {
		t.Fatalf("expected AGSpendAllAccounts=true to show 2 requests unfiltered, got filt=%v req=%d",
			st.AG.LocalAccountFiltered, st.AG.LocalReport.Today.RequestCount)
	}
	s.UpdatePrefs(func(p *core.Preferences) { p.AGSpendAllAccounts = false })
	s.RefreshAntigravityLocal()

	snapAliceBack := `{"plan_tier":"Ultra","email":"alice@gmail.com","quota":{"gemini-5h":{"remaining_fraction":0.7,"reset_in_seconds":3600},"gemini-weekly":{"remaining_fraction":0.95,"reset_in_seconds":345600}},"_captured_at":"` + now.Format(time.RFC3339) + `"}`
	if err := os.WriteFile(snapPath, []byte(snapAliceBack), 0o644); err != nil {
		t.Fatal(err)
	}
	s.RefreshAntigravity(false)
	st = s.ViewState()
	if st.AG.LocalReport.Today.RequestCount != 1 || st.AG.LocalReport.Today.OutputTokens != 10000 {
		t.Fatalf("expected Alice to see her 1 turn (10000 out), got req=%d out=%d",
			st.AG.LocalReport.Today.RequestCount, st.AG.LocalReport.Today.OutputTokens)
	}
	if st.AG.SavedFullWeekCostUSD != aliceSavedWeek {
		t.Fatalf("expected Alice SavedFullWeekCostUSD restored to %v, got %v", aliceSavedWeek, st.AG.SavedFullWeekCostUSD)
	}
}

func TestAGCredentialScopeEventIgnoresSameContentAndTriggersOnChange(t *testing.T) {
	tmp := t.TempDir()
	scopeFile := filepath.Join(tmp, "credential-user-scope")
	if err := os.WriteFile(scopeFile, []byte("scope-alice"), 0o644); err != nil {
		t.Fatal(err)
	}

	prefs := core.DefaultPreferences()
	prefs.AGOfficialEnabled = false // prevent spawning real agy sync during unit test
	s := &Store{
		dataDir:                 tmp,
		prefsPath:               filepath.Join(tmp, "prefs.json"),
		statePath:               filepath.Join(tmp, "state.json"),
		prefs:                   prefs,
		index:                   core.NewUsageIndex(),
		pstate:                  persistedState{Budget: core.NewRequestBudget(time.Now())},
		agCredScopePathOverride: scopeFile,
		agLastCredScope:         readAGCredScope(scopeFile),
		agCredScopeInit:         true,
	}

	// Rewriting identical content (e.g. agy CLI mtime touch) must NOT count as account switch.
	if err := os.WriteFile(scopeFile, []byte("scope-alice\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if s.onAGCredentialScopeEvent() {
		t.Fatal("expected identical scope content not to trigger account switch")
	}

	// Changing scope content triggers switch detection and timestamps agCredSwitchAt.
	if err := os.WriteFile(scopeFile, []byte("scope-bob"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !s.onAGCredentialScopeEvent() {
		t.Fatal("expected changed scope content to trigger account switch")
	}
	s.mu.RLock()
	if s.agLastCredScope != "scope-bob" || s.agCredSwitchAt.IsZero() {
		s.mu.RUnlock()
		t.Fatalf("expected agLastCredScope='scope-bob' and non-zero agCredSwitchAt, got %q / %v",
			s.agLastCredScope, s.agCredSwitchAt)
	}
	s.mu.RUnlock()
}

func TestClassifyAGAuthProbeFailure(t *testing.T) {
	// 1. Definitive revocation -> AuthRequired
	res := ClassifyAGAuthProbeFailure("E1128 08:00:00] oauth2: cannot fetch token: invalid_grant", true)
	if res.Kind != AGSyncAuthRequired {
		t.Fatalf("expected AuthRequired on invalid_grant, got %+v", res)
	}
	res = ClassifyAGAuthProbeFailure("W1128 08:00:00] keyringauth: no token stored", true)
	if res.Kind != AGSyncAuthRequired {
		t.Fatalf("expected AuthRequired on keyringauth: no token, got %+v", res)
	}

	// 2. Transient network/proxy errors during OAuth refresh -> Failed (not AuthRequired)
	res = ClassifyAGAuthProbeFailure("W1128 08:00:00] Post \"https://oauth2.googleapis.com/token\": EOF", true)
	if res.Kind != AGSyncFailed {
		t.Fatalf("expected transient Failed on oauth EOF, got %+v", res)
	}

	// 3. Keyring holds token -> never claim logged out on timeout (even if stdout/log mentioned login)
	res = ClassifyAGAuthProbeFailure("I1128 08:00:00] keyringauth: loaded token", true)
	if res.Kind != AGSyncFailed {
		t.Fatalf("expected Failed when keyring token exists, got %+v", res)
	}
	res = ClassifyAGAuthProbeFailure("I1128 08:00:00] keyringauth: loaded token\nYou are not logged into Antigravity.", false)
	if res.Kind != AGSyncFailed {
		t.Fatalf("expected Failed when keyring token exists alongside not-logged-in log, got %+v", res)
	}

	// 4. Explicit CLI unauthenticated messages -> AuthRequired even without authenticating timeout
	res = ClassifyAGAuthProbeFailure("E1214 16:08:03] error getting token source: You are not logged into Antigravity.", false)
	if res.Kind != AGSyncAuthRequired {
		t.Fatalf("expected AuthRequired on 'You are not logged into Antigravity.', got %+v", res)
	}
	res = ClassifyAGAuthProbeFailure("I1214 16:08:03] auth_manager.go:218] Starting OAuth authentication flow", false)
	if res.Kind != AGSyncAuthRequired {
		t.Fatalf("expected AuthRequired on Starting OAuth authentication flow, got %+v", res)
	}

	// 5. Authenticating timeout without keyring token or network error -> AuthRequired
	res = ClassifyAGAuthProbeFailure("I1128 08:00:00] starting cli", true)
	if res.Kind != AGSyncAuthRequired {
		t.Fatalf("expected AuthRequired on clean authenticating timeout, got %+v", res)
	}
}

func TestAGSyncWatermarkPlanSwitchAndPriorPersistence(t *testing.T) {
	tmp := t.TempDir()
	brainDir := filepath.Join(tmp, "brain")
	cliDir := filepath.Join(tmp, "cli")
	convDir := filepath.Join(brainDir, "conv-wm", ".system_generated", "logs")
	_ = os.MkdirAll(convDir, 0o755)
	_ = os.MkdirAll(cliDir, 0o755)

	now := time.Now().UTC()
	transcriptPath := filepath.Join(convDir, "transcript.jsonl")
	rec1 := `{"created_at":"` + now.Add(-10*time.Minute).Format(time.RFC3339) + `","model":"gemini-4-neon","input_tokens":10000,"cache_read_tokens":200000,"output_tokens":5000}` + "\n"
	_ = os.WriteFile(transcriptPath, []byte(rec1), 0o644)

	snapPath := filepath.Join(cliDir, "usage-monitor-snapshot.json")
	snapPro := `{"plan_tier":"Pro","email":"wm@example.com","quota":{"gemini-5h":{"remaining_fraction":0.7,"reset_in_seconds":3600},"gemini-weekly":{"remaining_fraction":0.8,"reset_in_seconds":345600}},"_captured_at":"` + now.Add(-5*time.Minute).Format(time.RFC3339) + `"}`
	_ = os.WriteFile(snapPath, []byte(snapPro), 0o644)

	prefs := core.DefaultPreferences()
	prefs.AGOfficialEnabled = false
	prefs.AGBrainDir = brainDir
	prefs.AGCLIConfigDir = cliDir

	s := &Store{
		dataDir:                 tmp,
		prefsPath:               filepath.Join(tmp, "prefs.json"),
		indexPath:               filepath.Join(tmp, "index.gob"),
		statePath:               filepath.Join(tmp, "state.json"),
		prefs:                   prefs,
		index:                   core.NewUsageIndex(),
		pstate:                  persistedState{Budget: core.NewRequestBudget(now)},
		agCredScopePathOverride: filepath.Join(tmp, "credential-user-scope"),
	}

	s.RefreshAntigravity(false)
	s.mu.RLock()
	if s.agLastSyncedTokens == nil || *s.agLastSyncedTokens != 215000 {
		s.mu.RUnlock()
		t.Fatalf("expected initial synced token watermark 215000, got %+v", s.agLastSyncedTokens)
	}
	s.mu.RUnlock()

	// Switching plan_tier from Pro to Ultra for the same account clears stale Pro saved basis.
	snapUltra := `{"plan_tier":"Ultra","email":"wm@example.com","quota":{"gemini-5h":{"remaining_fraction":0.99,"reset_in_seconds":3600},"gemini-weekly":{"remaining_fraction":0.995,"reset_in_seconds":345600}},"_captured_at":"` + now.Format(time.RFC3339) + `"}`
	_ = os.WriteFile(snapPath, []byte(snapUltra), 0o644)
	s.RefreshAntigravity(false)
	st := s.ViewState()
	if st.AG.SavedFullWeekCostUSD != 0 {
		t.Fatalf("expected Pro->Ultra plan switch on same account to clear saved Pro basis, got %v", st.AG.SavedFullWeekCostUSD)
	}
}

func TestAGOfflineAccountSwitchUsesCredScopeModTimeAndBackdates(t *testing.T) {
	tmp := t.TempDir()
	brainDir := filepath.Join(tmp, "brain")
	cliDir := filepath.Join(tmp, "cli")
	convDir := filepath.Join(brainDir, "conv-off", ".system_generated", "logs")
	_ = os.MkdirAll(convDir, 0o755)
	_ = os.MkdirAll(cliDir, 0o755)

	now := time.Now().UTC()
	prevStart := now.Add(-48 * time.Hour)
	credSwitchAt := now.Add(-20 * time.Hour)
	offlineTurn1 := now.Add(-10 * time.Hour)
	offlineTurn2 := now.Add(-1 * time.Hour)

	scopeFile := filepath.Join(tmp, "credential-user-scope")
	if err := os.WriteFile(scopeFile, []byte("scope-alice"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(scopeFile, credSwitchAt, credSwitchAt); err != nil {
		t.Fatal(err)
	}

	transcriptPath := filepath.Join(convDir, "transcript.jsonl")
	rec1 := `{"created_at":"` + offlineTurn1.Format(time.RFC3339) + `","model":"gemini-4-neon","input_tokens":10000,"cache_read_tokens":0,"output_tokens":1000}` + "\n"
	rec2 := `{"created_at":"` + offlineTurn2.Format(time.RFC3339) + `","model":"gemini-4-neon","input_tokens":10000,"cache_read_tokens":0,"output_tokens":1000}` + "\n"
	_ = os.WriteFile(transcriptPath, []byte(rec1+rec2), 0o644)

	snapPath := filepath.Join(cliDir, "usage-monitor-snapshot.json")
	snapAlice := `{"plan_tier":"Pro","email":"alice@example.com","quota":{"gemini-5h":{"remaining_fraction":0.8,"reset_in_seconds":3600},"gemini-weekly":{"remaining_fraction":0.7,"reset_in_seconds":345600}},"_captured_at":"` + now.Format(time.RFC3339) + `"}`
	_ = os.WriteFile(snapPath, []byte(snapAlice), 0o644)

	prefs := core.DefaultPreferences()
	prefs.AGOfficialEnabled = false
	prefs.AGBrainDir = brainDir
	prefs.AGCLIConfigDir = cliDir

	// 1. Cold start offline switch: previous timeline ended on Bob, snapshot now says Alice,
	// and credential-user-scope was modified at credSwitchAt (-20h). Both offline turns must attribute to Alice.
	s1 := &Store{
		dataDir:   tmp,
		prefsPath: filepath.Join(tmp, "prefs.json"),
		indexPath: filepath.Join(tmp, "index.gob"),
		statePath: filepath.Join(tmp, "state.json"),
		prefs:     prefs,
		index:     core.NewUsageIndex(),
		pstate: persistedState{
			Budget: core.NewRequestBudget(now),
			AGTimeline: core.AGAccountTimeline{
				Segments: []core.AGAccountSegment{
					{Email: "bob@example.com", Start: prevStart},
				},
			},
		},
		agCredScopePathOverride: scopeFile,
	}
	s1.RefreshAntigravity(false)
	st1 := s1.ViewState()
	if st1.AG.LocalReport.Week.RequestCount != 2 {
		t.Fatalf("expected offline switch attributed 2 week requests to Alice via credScope mtime, got %d", st1.AG.LocalReport.Week.RequestCount)
	}
	if len(s1.pstate.AGTimeline.Segments) != 2 || !s1.pstate.AGTimeline.Segments[1].Start.Equal(credSwitchAt.UTC()) {
		t.Fatalf("expected Alice segment start pinned to credSwitchAt %v, got %+v", credSwitchAt.UTC(), s1.pstate.AGTimeline.Segments)
	}

	// 2. Retroactive self-heal: persisted state already recorded Alice switch late at now-2m,
	// leaving the -10h/-1h records outside; refresh must backdate segment to credSwitchAt.
	lateSwitchAt := now.Add(-2 * time.Minute).UTC()
	s2 := &Store{
		dataDir:   tmp,
		prefsPath: filepath.Join(tmp, "prefs2.json"),
		indexPath: filepath.Join(tmp, "index2.gob"),
		statePath: filepath.Join(tmp, "state2.json"),
		prefs:     prefs,
		index:     core.NewUsageIndex(),
		pstate: persistedState{
			Budget: core.NewRequestBudget(now),
			AGTimeline: core.AGAccountTimeline{
				HasSwitched: true,
				Segments: []core.AGAccountSegment{
					{Email: "bob@example.com", Start: prevStart, End: &lateSwitchAt},
					{Email: "alice@example.com", Start: lateSwitchAt},
				},
			},
		},
		agCredScopePathOverride: scopeFile,
	}
	s2.RefreshAntigravity(false)
	st2 := s2.ViewState()
	if st2.AG.LocalReport.Week.RequestCount != 2 {
		t.Fatalf("expected backdated timeline to recover 2 week requests for Alice, got %d", st2.AG.LocalReport.Week.RequestCount)
	}
	if !s2.pstate.AGTimeline.Segments[1].Start.Equal(credSwitchAt.UTC()) || s2.pstate.AGTimeline.Segments[0].End == nil || !s2.pstate.AGTimeline.Segments[0].End.Equal(credSwitchAt.UTC()) {
		t.Fatalf("expected backdated boundary %v, got %+v", credSwitchAt.UTC(), s2.pstate.AGTimeline.Segments)
	}
}

func TestStoreAntigravityDesktopAccountMismatchSwitchesActiveAccountAndClearsStaleQuota(t *testing.T) {
	tmp := t.TempDir()
	brainDir := filepath.Join(tmp, "brain")
	cliDir := filepath.Join(tmp, "cli")
	deskDir := filepath.Join(tmp, "desktop")
	convDir := filepath.Join(brainDir, "conv-mismatch", ".system_generated", "logs")
	_ = os.MkdirAll(convDir, 0o755)
	_ = os.MkdirAll(cliDir, 0o755)
	_ = os.MkdirAll(deskDir, 0o755)

	now := time.Now().UTC()
	oldSnapAt := now.Add(-4 * time.Hour)
	credSwitchAt := now.Add(-15 * time.Minute)
	preTurn := now.Add(-2 * time.Hour)
	postTurn := now.Add(-5 * time.Minute)

	scopeFile := filepath.Join(deskDir, "credential-user-scope")
	if err := os.WriteFile(scopeFile, []byte("scope-new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(scopeFile, credSwitchAt, credSwitchAt); err != nil {
		t.Fatal(err)
	}
	appStorageFile := filepath.Join(deskDir, "app_storage.json")
	if err := os.WriteFile(appStorageFile, []byte(`{"agy.onboarding.lastLoginUsername":"New@Gmail.com"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	transcriptPath := filepath.Join(convDir, "transcript.jsonl")
	recPre := `{"created_at":"` + preTurn.Format(time.RFC3339) + `","model":"gemini-4-neon","input_tokens":50000,"cache_read_tokens":0,"output_tokens":5000}` + "\n"
	recPost := `{"created_at":"` + postTurn.Format(time.RFC3339) + `","model":"gemini-4-neon","input_tokens":10000,"cache_read_tokens":0,"output_tokens":1000}` + "\n"
	if err := os.WriteFile(transcriptPath, []byte(recPre+recPost), 0o644); err != nil {
		t.Fatal(err)
	}

	snapPath := filepath.Join(cliDir, "usage-monitor-snapshot.json")
	snapOld := `{"plan_tier":"Google AI Pro","email":"old@gmail.com","quota":{"gemini-5h":{"remaining_fraction":0.4,"reset_in_seconds":3600},"gemini-weekly":{"remaining_fraction":0.3,"reset_in_seconds":345600}},"_captured_at":"` + oldSnapAt.Format(time.RFC3339) + `"}`
	if err := os.WriteFile(snapPath, []byte(snapOld), 0o644); err != nil {
		t.Fatal(err)
	}

	prefs := core.DefaultPreferences()
	prefs.AGOfficialEnabled = false
	prefs.AGBrainDir = brainDir
	prefs.AGCLIConfigDir = cliDir

	s := &Store{
		dataDir:                  tmp,
		prefsPath:                filepath.Join(tmp, "prefs.json"),
		indexPath:                filepath.Join(tmp, "index.gob"),
		statePath:                filepath.Join(tmp, "state.json"),
		prefs:                    prefs,
		index:                    core.NewUsageIndex(),
		agCredScopePathOverride:  scopeFile,
		agAppStoragePathOverride: appStorageFile,
		pstate: persistedState{
			Budget: core.NewRequestBudget(now),
			AGTimeline: core.AGAccountTimeline{
				Segments: []core.AGAccountSegment{
					{Email: "old@gmail.com", Start: now.Add(-24 * time.Hour)},
				},
			},
		},
	}

	// 1. Stale old@gmail.com snapshot + newer credential-user-scope + Desktop new@gmail.com
	// -> switches ActiveEmail to new@gmail.com, clears stale buckets, flags SnapshotMismatchEmail,
	// and isolates local stats so only post-switch requests count for new@gmail.com.
	s.RefreshAntigravity(false)
	st := s.ViewState()
	if st.AG.ActiveEmail != "new@gmail.com" {
		t.Fatalf("expected ActiveEmail=new@gmail.com, got %q", st.AG.ActiveEmail)
	}
	if st.AG.SnapshotMismatchEmail != "old@gmail.com" {
		t.Fatalf("expected SnapshotMismatchEmail=old@gmail.com, got %q", st.AG.SnapshotMismatchEmail)
	}
	if len(st.AG.OfficialReport.Buckets) != 0 || st.AG.OfficialReport.HasSnapshot() {
		t.Fatalf("expected stale previous account quota cleared on mismatch, got %+v", st.AG.OfficialReport)
	}
	if !st.AG.LocalAccountFiltered || st.AG.LocalReport.Today.RequestCount != 1 {
		t.Fatalf("expected post-switch local account filter with 1 request, got filtered=%v reqs=%d",
			st.AG.LocalAccountFiltered, st.AG.LocalReport.Today.RequestCount)
	}

	// 2. Subsequent fresh snapshot for new@gmail.com clears SnapshotMismatchEmail and restores quotas.
	snapNew := `{"plan_tier":"Google AI Ultra","email":"new@gmail.com","quota":{"gemini-5h":{"remaining_fraction":0.9,"reset_in_seconds":3600},"gemini-weekly":{"remaining_fraction":0.85,"reset_in_seconds":345600}},"_captured_at":"` + now.Format(time.RFC3339) + `"}`
	if err := os.WriteFile(snapPath, []byte(snapNew), 0o644); err != nil {
		t.Fatal(err)
	}
	s.RefreshAntigravity(false)
	st = s.ViewState()
	if st.AG.SnapshotMismatchEmail != "" {
		t.Fatalf("expected SnapshotMismatchEmail cleared after fresh snapshot, got %q", st.AG.SnapshotMismatchEmail)
	}
	if !st.AG.OfficialReport.HasSnapshot() || st.AG.OfficialReport.PrimaryFiveHour == nil || st.AG.OfficialReport.PrimaryFiveHour.UsedPercentInt() != 10 {
		t.Fatalf("expected restored 5h=10%% for new@gmail.com, got %+v", st.AG.OfficialReport)
	}

	// 3. Fresh CLI snapshot captured AFTER credSwitchAt for another account (e.g. cli-only login)
	// must win over older Desktop app_storage.json with no false mismatch.
	snapFreshCLI := `{"plan_tier":"Google AI Pro","email":"cli@gmail.com","quota":{"gemini-5h":{"remaining_fraction":0.8,"reset_in_seconds":3600}},"_captured_at":"` + now.Add(time.Minute).Format(time.RFC3339) + `"}`
	if err := os.WriteFile(snapPath, []byte(snapFreshCLI), 0o644); err != nil {
		t.Fatal(err)
	}
	s.RefreshAntigravity(false)
	st = s.ViewState()
	if st.AG.SnapshotMismatchEmail != "" {
		t.Fatalf("expected no mismatch when CLI snapshot is newer than credSwitchAt, got %q", st.AG.SnapshotMismatchEmail)
	}
	if st.AG.ActiveEmail != "cli@gmail.com" || len(st.AG.OfficialReport.Buckets) == 0 {
		t.Fatalf("expected fresh CLI account cli@gmail.com to win, got active=%q buckets=%d",
			st.AG.ActiveEmail, len(st.AG.OfficialReport.Buckets))
	}
}

func TestStoreMarkAGRoutingEventsReadPersists(t *testing.T) {
	tmp := t.TempDir()
	s := &Store{
		dataDir:   tmp,
		prefsPath: filepath.Join(tmp, "prefs.json"),
		indexPath: filepath.Join(tmp, "index.gob"),
		statePath: filepath.Join(tmp, "state.json"),
		prefs:     core.DefaultPreferences(),
		index:     core.NewUsageIndex(),
		pstate:    persistedState{Budget: core.NewRequestBudget(time.Now())},
	}

	key := "v1|conv-123|telemetry_drift|1797235449000|gemini-4-neon:high"
	s.MarkAGRoutingEventsRead([]string{key})
	st := s.ViewState()
	if !st.AG.RoutingReadEventKeys[key] {
		t.Fatalf("expected key %q marked read in view state, got %+v", key, st.AG.RoutingReadEventKeys)
	}

	// Reload persisted state to confirm state.json persistence.
	s2 := &Store{
		dataDir:   tmp,
		statePath: filepath.Join(tmp, "state.json"),
	}
	s2.loadPersistedState()
	if _, ok := s2.pstate.AGRoutingReadAt[key]; !ok {
		t.Fatalf("expected key %q persisted in state.json, got %+v", key, s2.pstate.AGRoutingReadAt)
	}
}
