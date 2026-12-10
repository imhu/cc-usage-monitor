package service

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo"

	"ccmonitor/internal/core"
	"ccmonitor/internal/platform"
)

type AGViewState struct {
	LocalReport          core.AGLocalUsageReport
	OfficialReport       core.AGOfficialQuotaReport
	Execution            core.AGExecutionState
	BridgeStatus         core.AGBridgeStatus
	CLIBinaryPath        string
	Processes            []platform.ClaudeTask
	RunningAgents        core.AGRunningAgentSummary
	WeeklyQuotaEstimate  *core.AGQuotaCapacityEstimate
	IsRefreshing         bool
	IsSyncing            bool
	AuthRequired         bool
	Feedback             string
	BrainDir             string
	HasBrainDir          bool
	CLIConfigDir         string
	SnapshotPath         string
	SavedFullWeekCostUSD float64
	SavedFullWeekTokens  int64
	HasMultipleAccounts  bool
	LocalAccountFiltered bool
}

func agTranscriptSources(customBrain, customCLI string) []core.AGTranscriptSource {
	if strings.TrimSpace(customBrain) != "" {
		b := platform.AGBrainDir(customBrain)
		return []core.AGTranscriptSource{{
			BrainDir:         b,
			ConversationsDir: platform.AGDesktopConversationsDir(b),
		}}
	}
	return []core.AGTranscriptSource{
		{
			BrainDir:         platform.AGBrainDir(""),
			ConversationsDir: platform.AGDesktopConversationsDir(""),
		},
		{
			BrainDir:         platform.AGCLIBrainDir(customCLI),
			ConversationsDir: platform.AGCLIConversationsDir(customCLI),
		},
	}
}

func agTranscriptSourcesKey(sources []core.AGTranscriptSource) string {
	var parts []string
	for _, s := range sources {
		parts = append(parts, s.BrainDir+"|"+s.ConversationsDir)
	}
	return strings.Join(parts, ";")
}

func (s *Store) ensureAGLocked() {
	if s.agSyncer == nil {
		s.agSyncer = NewAGSilentSyncer()
	}
	if s.agLedger == nil {
		ledgerPath := ""
		if strings.TrimSpace(s.dataDir) != "" {
			ledgerPath = filepath.Join(s.dataDir, "usage-monitor-ledger-v1.json")
		}
		s.agLedger = core.NewAGUsageLedger(ledgerPath)
	}
	if s.agQuotaEstimator == nil {
		calPath := ""
		if strings.TrimSpace(s.dataDir) != "" {
			calPath = filepath.Join(s.dataDir, "usage-monitor-quota-calibration-v1.json")
		}
		s.agQuotaEstimator = core.NewAGQuotaEstimator(calPath)
	}
	if s.agRunningDetector == nil {
		s.agRunningDetector = core.NewAGRunningAgentDetector()
	}
	sources := agTranscriptSources(s.prefs.AGBrainDir, s.prefs.AGCLIConfigDir)
	srcKey := agTranscriptSourcesKey(sources)
	if s.agIndex == nil {
		s.agIndex = core.NewAGTranscriptIndexWithSources(sources)
		s.agIndex.SetLedger(s.agLedger)
		s.agIndexDir = srcKey
	} else if !strings.EqualFold(s.agIndexDir, srcKey) {
		s.agIndex.SetSources(sources)
		s.agIndexDir = srcKey
	}
}

func (s *Store) agBridgeInstallerLocked() core.AGBridgeInstaller {
	exe, _ := os.Executable()
	return core.AGBridgeInstaller{
		CLIConfigDir:   platform.AGCLIConfigDir(s.prefs.AGCLIConfigDir),
		CaptureExePath: exe,
	}
}

func (s *Store) agViewStateLocked() AGViewState {
	if s.agRunningDetector == nil {
		s.agRunningDetector = core.NewAGRunningAgentDetector()
	}
	brainDir := platform.AGBrainDir(s.prefs.AGBrainDir)
	cliDir := platform.AGCLIConfigDir(s.prefs.AGCLIConfigDir)
	snapPath := filepath.Join(cliDir, "usage-monitor-snapshot.json")
	_, brainErr := os.Stat(brainDir)

	procs := make([]platform.ClaudeTask, len(s.agProcs))
	copy(procs, s.agProcs)

	savedCost, savedToks := s.agSavedFullWeekLocked()
	var weeklyEst *core.AGQuotaCapacityEstimate
	if s.agWeeklyEstimate != nil {
		cp := *s.agWeeklyEstimate
		weeklyEst = &cp
	}

	return AGViewState{
		LocalReport:          s.agLocal,
		OfficialReport:       s.agOfficial,
		Execution:            s.agExecution,
		BridgeStatus:         s.agBridge,
		CLIBinaryPath:        s.agCLIPath,
		Processes:            procs,
		RunningAgents:        s.agRunningAgents,
		WeeklyQuotaEstimate:  weeklyEst,
		IsRefreshing:         s.agRefreshing,
		IsSyncing:            s.agSyncing,
		AuthRequired:         s.agAuthRequired,
		Feedback:             s.agFeedback,
		BrainDir:             brainDir,
		HasBrainDir:          brainErr == nil,
		CLIConfigDir:         cliDir,
		SnapshotPath:         snapPath,
		SavedFullWeekCostUSD: savedCost,
		SavedFullWeekTokens:  savedToks,
		HasMultipleAccounts:  s.pstate.AGTimeline.HasMultipleAccounts(),
		LocalAccountFiltered: s.agLocalFiltered,
	}
}

func (s *Store) agActiveEmailLocked() string {
	if email := core.NormalizeAGEmail(s.agOfficial.Email); email != "" {
		return email
	}
	return core.NormalizeAGEmail(s.agActiveEmail)
}

func (s *Store) agSavedFullWeekLocked() (float64, int64) {
	return s.agSavedFullWeekForEmailLocked(s.agActiveEmailLocked())
}

func (s *Store) agSavedFullWeekForEmailLocked(email string) (float64, int64) {
	email = core.NormalizeAGEmail(email)
	if email != "" {
		if acct, ok := s.pstate.AGAccounts[email]; ok {
			return acct.FullWeekCostUSD, acct.FullWeekTokens
		}
		return 0, 0
	}
	if len(s.pstate.AGAccounts) == 0 {
		return s.prefs.AGSavedFullWeekCostUSD, s.prefs.AGSavedFullWeekTokens
	}
	return 0, 0
}

func (s *Store) agCredScopePathLocked() string {
	if strings.TrimSpace(s.agCredScopePathOverride) != "" {
		return s.agCredScopePathOverride
	}
	return platform.AGCredentialScopeFile()
}

func readAGCredScope(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var buf [256]byte
	n, _ := f.Read(buf[:])
	return strings.TrimSpace(string(buf[:n]))
}

func (s *Store) startAG() {
	SweepStaleAGProbeTempDirs()
	s.RefreshAntigravity(false)
	s.mu.RLock()
	enabled := s.prefs.AGOfficialEnabled
	s.mu.RUnlock()
	if enabled {
		s.SyncAntigravityOfficial(false)
	}
	go s.runAGScheduler()
	go s.startAGWatchers()
}

func (s *Store) runAGScheduler() {
	for {
		s.mu.RLock()
		sec := s.prefs.AGSyncIntervalSec
		ctx := s.ctx
		s.mu.RUnlock()
		if sec < 10 {
			sec = 10
		}
		if ctx == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(sec) * time.Second):
			s.RefreshAntigravity(false)
		}
	}
}

func (s *Store) startAGWatchers() {
	s.mu.Lock()
	if s.ctx == nil {
		s.mu.Unlock()
		return
	}
	if s.agWatchCancel != nil {
		s.agWatchCancel()
	}
	wctx, wcancel := context.WithCancel(s.ctx)
	s.agWatchCancel = wcancel
	if s.agRunningDetector == nil {
		s.agRunningDetector = core.NewAGRunningAgentDetector()
	}
	brainDir := platform.AGBrainDir(s.prefs.AGBrainDir)
	cliDir := platform.AGCLIConfigDir(s.prefs.AGCLIConfigDir)
	cliBrainDir := ""
	if strings.TrimSpace(s.prefs.AGBrainDir) == "" {
		cliBrainDir = platform.AGCLIBrainDir(s.prefs.AGCLIConfigDir)
	}
	credScopePath := s.agCredScopePathLocked()
	s.agLastCredScope = readAGCredScope(credScopePath)
	s.agCredScopeInit = true
	s.mu.Unlock()

	if _, err := os.Stat(cliDir); err == nil {
		go s.watchDir(wctx, cliDir, false, func() {
			s.RefreshAntigravity(false)
		})
	}
	if _, err := os.Stat(brainDir); err == nil {
		go s.watchDir(wctx, brainDir, true, func() {
			s.RefreshAntigravity(false)
		})
	}
	if cliBrainDir != "" {
		if _, err := os.Stat(cliBrainDir); err == nil {
			go s.watchDir(wctx, cliBrainDir, true, func() {
				s.RefreshAntigravity(false)
			})
		}
	}
	if desktopDir := platform.AGDesktopConfigDir(); desktopDir != "" {
		if _, err := os.Stat(desktopDir); err == nil {
			go s.watchDir(wctx, desktopDir, false, func() {
				s.onAGCredentialScopeEvent()
			})
		}
	}
}

func (s *Store) onAGCredentialScopeEvent() bool {
	s.mu.Lock()
	cur := readAGCredScope(s.agCredScopePathLocked())
	if !s.agCredScopeInit {
		s.agLastCredScope = cur
		s.agCredScopeInit = true
		s.mu.Unlock()
		return false
	}
	if cur == s.agLastCredScope {
		s.mu.Unlock()
		return false
	}
	s.agLastCredScope = cur
	s.agCredSwitchAt = time.Now().UTC()
	enabled := s.prefs.AGOfficialEnabled
	syncing := s.agSyncing
	ctx := s.ctx
	s.mu.Unlock()

	if !enabled {
		return true
	}
	if !syncing {
		go s.SyncAntigravityOfficial(true)
	} else {
		go func() {
			if ctx != nil {
				select {
				case <-ctx.Done():
					return
				case <-time.After(2 * time.Second):
				}
			} else {
				time.Sleep(2 * time.Second)
			}
			s.SyncAntigravityOfficial(true)
		}()
	}
	return true
}

func readAGCredScopeModTime(path string) (time.Time, bool) {
	if strings.TrimSpace(path) == "" {
		return time.Time{}, false
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return time.Time{}, false
	}
	return info.ModTime().UTC(), true
}

func (s *Store) applyAGAccountStateLocked(official core.AGOfficialQuotaReport, now time.Time) (activeEmail string, switched bool) {
	email := core.NormalizeAGEmail(official.Email)
	if email == "" {
		return core.NormalizeAGEmail(s.agActiveEmail), false
	}
	observeAt := now.UTC()
	freshWatcherSwitch := !s.agCredSwitchAt.IsZero() && now.Sub(s.agCredSwitchAt) <= 2*time.Minute
	if s.agActiveEmail != "" && s.agActiveEmail != email {
		if freshWatcherSwitch {
			observeAt = s.agCredSwitchAt.UTC()
		} else if official.SnapshotCapturedAt != nil && !official.SnapshotCapturedAt.After(now) {
			observeAt = official.SnapshotCapturedAt.UTC()
		}
	} else if s.agActiveEmail == "" && len(s.pstate.AGTimeline.Segments) > 0 {
		if official.SnapshotCapturedAt != nil && !official.SnapshotCapturedAt.After(now) {
			observeAt = official.SnapshotCapturedAt.UTC()
		}
	}
	if segs := s.pstate.AGTimeline.Segments; len(segs) > 0 && !freshWatcherSwitch {
		lastSeg := segs[len(segs)-1]
		if core.NormalizeAGEmail(lastSeg.Email) != email {
			if credMod, ok := readAGCredScopeModTime(s.agCredScopePathLocked()); ok &&
				!credMod.After(observeAt) && credMod.After(lastSeg.Start.Add(time.Minute)) {
				observeAt = credMod
			}
		}
	}

	changed, tlSwitched := s.pstate.AGTimeline.Observe(email, observeAt)
	if !tlSwitched {
		if credMod, ok := readAGCredScopeModTime(s.agCredScopePathLocked()); ok {
			if s.pstate.AGTimeline.BackdateActiveSegment(email, credMod) {
				changed = true
			}
		}
	}
	memSwitched := s.agActiveEmail != "" && s.agActiveEmail != email
	if tlSwitched || memSwitched {
		s.agLastAlertKey = ""
		s.agLastSyncedTokens = nil
		s.agElapsedResetEpoch = 0
		s.agElapsedResetAttempts = 0
		s.agElapsedResetFastSuspended = false
		s.agCredSwitchAt = time.Time{}
		switched = true
	}
	s.agActiveEmail = email
	if changed {
		s.savePersistedStateLocked()
	}
	return email, switched
}

func (s *Store) computeAGReports(now time.Time, idx *core.AGTranscriptIndex, estimator *core.AGQuotaEstimator, snapPath string, billingDay int) (
	official core.AGOfficialQuotaReport,
	local core.AGLocalUsageReport,
	execState core.AGExecutionState,
	weeklyEst *core.AGQuotaCapacityEstimate,
	activeEmail string,
	filtered bool,
) {
	snap := core.LoadAGSnapshot(snapPath)
	official = core.EvaluateAGQuota(snap, now)
	var fiveHourReset, weeklyReset *time.Time
	if official.PrimaryFiveHour != nil {
		fiveHourReset = official.PrimaryFiveHour.ResetTime
	}
	if official.PrimaryWeekly != nil {
		weeklyReset = official.PrimaryWeekly.ResetTime
	}
	recs, convCount := idx.Refresh()
	localExec := idx.ExecutionState(now)
	execState = core.EvaluateAGExecution(localExec, official, now)

	s.mu.Lock()
	activeEmail, _ = s.applyAGAccountStateLocked(official, now)
	includeAll := s.prefs.AGSpendAllAccounts
	filteredRecs, filteredConvCount, isFiltered := s.pstate.AGTimeline.FilterRecords(recs, activeEmail, includeAll)
	if !isFiltered {
		filteredConvCount = convCount
	}
	fbCost, fbToks := s.agSavedFullWeekForEmailLocked(activeEmail)
	s.mu.Unlock()

	local = core.AggregateAGUsageWithWindows(filteredRecs, filteredConvCount, now, fiveHourReset, weeklyReset, billingDay)

	if estimator != nil {
		geminiWeek := core.SummarizeAGGeminiWeekUntil(filteredRecs, now, weeklyReset, official.SnapshotCapturedAt)
		weeklyUsed := 0.0
		if official.PrimaryWeekly != nil && !official.PrimaryWeekly.IsResetElapsed {
			weeklyUsed = official.PrimaryWeekly.UsedFraction
		}
		recordObs := !includeAll &&
			official.PrimaryWeekly != nil &&
			!official.PrimaryWeekly.IsResetElapsed &&
			!official.IsStale
		weeklyEst = estimator.ObserveAndEstimateWeekly(
			activeEmail,
			weeklyReset,
			weeklyUsed,
			geminiWeek.EstimatedCostUSD,
			geminiWeek.TotalTokens(),
			geminiWeek.RequestCount,
			recordObs,
			fbCost,
			fbToks,
			official.SnapshotCapturedAt,
			official.PlanTier,
		)
	}
	return official, local, execState, weeklyEst, activeEmail, isFiltered
}

func detectAGRunningAgentsFromProcs(detector *core.AGRunningAgentDetector, procs []platform.ClaudeTask, brainDir, cliDir string, now time.Time) core.AGRunningAgentSummary {
	desktopAlive, cliAlive := false, false
	for _, p := range procs {
		switch p.Name {
		case "Antigravity", "Language Server":
			desktopAlive = true
		case "agy CLI":
			cliAlive = true
		}
	}
	if detector == nil {
		if !desktopAlive && !cliAlive {
			return core.AGRunningAgentSummary{}
		}
		return core.DetectAGRunningAgents(
			platform.AGDesktopSummaryDBPath(brainDir),
			platform.AGCLISummaryDBPath(cliDir),
			desktopAlive,
			cliAlive,
			now,
		)
	}
	return detector.Detect(
		platform.AGDesktopSummaryDBPath(brainDir),
		platform.AGCLISummaryDBPath(cliDir),
		desktopAlive,
		cliAlive,
		now,
	)
}

func (s *Store) syncAGFullWeekBasisLocked(official core.AGOfficialQuotaReport, local core.AGLocalUsageReport, weeklyEst *core.AGQuotaCapacityEstimate, activeEmail string) {
	if normTier := core.NormalizeAGPlanTier(official.PlanTier); normTier != "" && activeEmail != "" {
		if s.agLastPlanTierByEmail == nil {
			s.agLastPlanTierByEmail = map[string]string{}
		}
		if prevTier, ok := s.agLastPlanTierByEmail[activeEmail]; ok && prevTier != normTier {
			if s.pstate.AGAccounts != nil {
				delete(s.pstate.AGAccounts, activeEmail)
				s.savePersistedStateLocked()
			}
			if s.prefs.AGSavedFullWeekCostUSD != 0 || s.prefs.AGSavedFullWeekTokens != 0 {
				s.prefs.AGSavedFullWeekCostUSD = 0
				s.prefs.AGSavedFullWeekTokens = 0
				if s.prefsPath != "" {
					_ = core.SavePreferences(s.prefsPath, s.prefs)
				}
			}
		}
		s.agLastPlanTierByEmail[activeEmail] = normTier
	}

	if !s.prefs.AGSpendAllAccounts && activeEmail != "" {
		var fullCost float64
		var fullToks int64
		hasUpdate := false
		if weeklyEst != nil && weeklyEst.FullCostUSD > 0 && !math.IsNaN(weeklyEst.FullCostUSD) && !math.IsInf(weeklyEst.FullCostUSD, 0) {
			fullCost = weeklyEst.FullCostUSD
			fullToks = weeklyEst.FullTokens
			hasUpdate = true
		} else if (weeklyEst == nil) &&
			official.PrimaryWeekly != nil &&
			!official.PrimaryWeekly.IsResetElapsed &&
			official.PrimaryWeekly.UsedFraction >= 0.10 &&
			local.Week.EstimatedCostUSD > 0 {
			fullCost = local.Week.EstimatedCostUSD / official.PrimaryWeekly.UsedFraction
			fullToks = int64(float64(local.Week.TotalTokens()) / official.PrimaryWeekly.UsedFraction)
			hasUpdate = true
		}
		if hasUpdate {
			if s.pstate.AGAccounts == nil {
				s.pstate.AGAccounts = map[string]core.AGAccountPersistedState{}
			}
			prev := s.pstate.AGAccounts[activeEmail]
			if math.Abs(prev.FullWeekCostUSD-fullCost) > 0.01 || prev.FullWeekTokens != fullToks {
				s.pstate.AGAccounts[activeEmail] = core.AGAccountPersistedState{
					FullWeekCostUSD: fullCost,
					FullWeekTokens:  fullToks,
				}
				s.savePersistedStateLocked()
			}
		}
	}

	var wantCost float64
	var wantToks int64
	if activeEmail != "" {
		if acct, ok := s.pstate.AGAccounts[activeEmail]; ok {
			wantCost = acct.FullWeekCostUSD
			wantToks = acct.FullWeekTokens
		}
	} else if len(s.pstate.AGAccounts) == 0 {
		wantCost = s.prefs.AGSavedFullWeekCostUSD
		wantToks = s.prefs.AGSavedFullWeekTokens
	}
	if math.Abs(s.prefs.AGSavedFullWeekCostUSD-wantCost) > 0.01 || s.prefs.AGSavedFullWeekTokens != wantToks {
		s.prefs.AGSavedFullWeekCostUSD = wantCost
		s.prefs.AGSavedFullWeekTokens = wantToks
		if s.prefsPath != "" {
			_ = core.SavePreferences(s.prefsPath, s.prefs)
		}
	}
}

func (s *Store) SetActiveProvider(p core.ProviderKind) {
	norm := core.NormalizeProvider(p)
	s.UpdatePrefs(func(pr *core.Preferences) {
		pr.ActiveProvider = norm
	})
	if norm == core.ProviderAntigravity {
		s.mu.RLock()
		needExit := s.ctx != nil && (s.exitPlace == nil || s.exitFailed)
		s.mu.RUnlock()
		if needExit {
			go s.CheckExit(false)
		}
	}
}

func (s *Store) RefreshAntigravity(forceSync bool) {
	s.mu.Lock()
	s.ensureAGLocked()
	idx := s.agIndex
	estimator := s.agQuotaEstimator
	detector := s.agRunningDetector
	inst := s.agBridgeInstallerLocked()
	customCLI := s.prefs.AGAgyCLIPath
	customBrain := s.prefs.AGBrainDir
	customCLIDir := s.prefs.AGCLIConfigDir
	billingDay := s.prefs.AGBillingAnchorDay
	enabled := s.prefs.AGOfficialEnabled
	s.agRefreshing = true
	s.mu.Unlock()
	s.notify()

	now := time.Now()
	bridgeStatus := inst.Status()
	cliPath := platform.LocateAgyBinary(customCLI)
	official, local, execState, weeklyEst, activeEmail, isFiltered := s.computeAGReports(now, idx, estimator, inst.SnapshotPath(), billingDay)
	procs := platform.ListAntigravityProcesses()
	runningAgents := detectAGRunningAgentsFromProcs(detector, procs, customBrain, customCLIDir, now)

	s.mu.Lock()
	s.agBridge = bridgeStatus
	s.agCLIPath = cliPath
	s.agOfficial = official
	s.agLocal = local
	s.agExecution = execState
	s.agWeeklyEstimate = weeklyEst
	s.agLocalFiltered = isFiltered
	s.syncAGFullWeekBasisLocked(official, local, weeklyEst, activeEmail)
	s.agProcs = procs
	s.agRunningAgents = runningAgents
	s.agRefreshing = false
	if official.AgentState == "authenticating" && len(official.Buckets) == 0 {
		hasKnownAccount := strings.TrimSpace(official.Email) != "" || strings.TrimSpace(s.agActiveEmail) != ""
		if !hasKnownAccount || !official.HasSnapshot() || official.StaleAge >= 15*time.Second {
			s.agAuthRequired = true
		}
	} else if official.HasSnapshot() && len(official.Buckets) > 0 {
		s.agAuthRequired = false
		s.agConsecutiveAuthRequired = 0
	}

	curTokens := local.Week.TotalTokens()
	tokensIncreasedSinceSync := false
	if s.agLastSyncedTokens != nil {
		if curTokens < *s.agLastSyncedTokens {
			// Weekly cycle rolled over: re-baseline token watermark.
			v := curTokens
			s.agLastSyncedTokens = &v
			tokensIncreasedSinceSync = curTokens > 0
		} else {
			tokensIncreasedSinceSync = curTokens > *s.agLastSyncedTokens
		}
	} else {
		v := curTokens
		s.agLastSyncedTokens = &v
	}

	var elapsedEpoch float64
	for _, b := range official.Buckets {
		if b.IsResetElapsed && b.ResetTime != nil {
			elapsedEpoch = float64(b.ResetTime.Unix())
			break
		}
	}
	if elapsedEpoch == 0 {
		s.agElapsedResetEpoch = 0
		s.agElapsedResetAttempts = 0
		s.agElapsedResetFastSuspended = false
	} else if s.agElapsedResetEpoch == 0 || math.Abs(elapsedEpoch-s.agElapsedResetEpoch) > 60 {
		s.agElapsedResetEpoch = elapsedEpoch
		s.agElapsedResetAttempts = 0
		s.agElapsedResetFastSuspended = false
	}

	alreadySyncing := s.agSyncing
	wakeGraceUntil := s.agWakeGraceUntil
	authRequired := s.agAuthRequired
	sinceLastAttempt := now.Sub(s.agLastAutoSync)
	if s.agLastAutoSync.IsZero() {
		sinceLastAttempt = 24 * time.Hour
	}

	elapsedFastSyncDue := false
	if !alreadySyncing && !now.Before(wakeGraceUntil) && elapsedEpoch > 0 && !s.agElapsedResetFastSuspended {
		backoffs := []time.Duration{60 * time.Second, 180 * time.Second, 600 * time.Second}
		if s.agElapsedResetAttempts < len(backoffs) {
			if sinceLastAttempt >= backoffs[s.agElapsedResetAttempts] {
				elapsedFastSyncDue = true
				s.agElapsedResetAttempts++
				if s.agElapsedResetAttempts >= len(backoffs) {
					s.agElapsedResetFastSuspended = true
				}
			}
		} else {
			s.agElapsedResetFastSuspended = true
		}
	}

	alertEnabled := s.prefs.AGAlertEnabled
	zh := s.prefs.IsChinese()
	lastAlert := s.agLastAlertKey
	alertKey, alertTitle, alertBody := evaluateAGAlert(official, alertEnabled, zh)
	if alertKey != "" && alertKey != lastAlert {
		s.agLastAlertKey = alertKey
	} else {
		alertKey = ""
	}
	s.mu.Unlock()
	s.notify()

	if alertKey != "" {
		go func(t, b string) {
			_ = mygo.NewNotification(mygo.NotificationOptions{Title: t, Body: b}).Show()
		}(alertTitle, alertBody)
	}

	if !enabled || cliPath == "" {
		return
	}

	if forceSync || elapsedFastSyncDue {
		go s.syncAntigravityOfficial(true, forceSync)
		return
	}

	if !alreadySyncing && !now.Before(wakeGraceUntil) && sinceLastAttempt >= 60*time.Second {
		age := official.StaleAge
		needsPeriodic := !official.HasSnapshot() || age >= 180*time.Second || (tokensIncreasedSinceSync && age >= 60*time.Second)
		needsAuthSelfHeal := authRequired && strings.TrimSpace(official.Email) != "" && sinceLastAttempt >= 120*time.Second
		if needsPeriodic || needsAuthSelfHeal {
			go s.syncAntigravityOfficial(false, false)
		}
	}
}

// SyncAntigravityOnPanelOpen triggers a fast official quota sync when opening the panel if the
// cached snapshot is missing or >= 60s old (with a 15s cooldown to coalesce rapid toggles).
func (s *Store) SyncAntigravityOnPanelOpen() {
	s.mu.RLock()
	enabled := s.prefs.AGOfficialEnabled
	cliPath := platform.LocateAgyBinary(s.prefs.AGAgyCLIPath)
	hasSnap := s.agOfficial.HasSnapshot()
	age := s.agOfficial.StaleAge
	lastAttempt := s.agLastAutoSync
	s.mu.RUnlock()

	if !enabled || cliPath == "" {
		return
	}
	sinceLastAttempt := time.Since(lastAttempt)
	if lastAttempt.IsZero() {
		sinceLastAttempt = 24 * time.Hour
	}
	if (!hasSnap || age >= 60*time.Second) && sinceLastAttempt >= 15*time.Second {
		s.syncAntigravityOfficial(true, false)
	} else {
		s.syncAntigravityOfficial(false, false)
	}
}

func (s *Store) SyncAntigravityOfficial(force bool) {
	s.syncAntigravityOfficial(force, false)
}

func (s *Store) SyncAntigravityOfficialUser() {
	s.syncAntigravityOfficial(true, true)
}

func (s *Store) syncAntigravityOfficial(force, userInitiated bool) {
	s.mu.Lock()
	s.ensureAGLocked()
	if s.agSyncing {
		s.mu.Unlock()
		return
	}
	if !force && !s.agLastAutoSync.IsZero() && time.Since(s.agLastAutoSync) < 60*time.Second {
		s.mu.Unlock()
		return
	}
	if s.agRetryTimer != nil {
		s.agRetryTimer.Stop()
		s.agRetryTimer = nil
	}
	customCLI := s.prefs.AGAgyCLIPath
	inst := s.agBridgeInstallerLocked()
	syncer := s.agSyncer
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	zh := s.prefs.IsChinese()
	s.agSyncing = true
	s.agLastAutoSync = time.Now()
	s.mu.Unlock()
	s.notify()

	cliPath := platform.LocateAgyBinary(customCLI)
	res := syncer.Sync(ctx, cliPath, inst.SnapshotPath(), 22*time.Second)

	s.mu.Lock()
	s.agSyncing = false
	s.agCLIPath = cliPath
	switch res.Kind {
	case AGSyncSynced:
		s.agConsecutiveAuthRequired = 0
		s.agTransientRetryAttempt = 0
		s.agAuthRequired = false
		s.agFeedback = ""
		wkTok := s.agLocal.Week.TotalTokens()
		s.agLastSyncedTokens = &wkTok
	case AGSyncAuthRequired:
		hasKnownAccount := s.agOfficial.HasSnapshot() && strings.TrimSpace(s.agOfficial.Email) != ""
		if hasKnownAccount && s.agConsecutiveAuthRequired == 0 && !userInitiated {
			// Guard against single-shot proxy/wake glitches on a known account: confirm once in 15s.
			s.agConsecutiveAuthRequired = 1
			s.scheduleAGSilentRetryLocked(15*time.Second, true)
		} else {
			s.agConsecutiveAuthRequired++
			s.agAuthRequired = true
			if zh {
				s.agFeedback = "agy CLI 需要重新登录，点击按钮在终端完成登录后即可关闭终端。"
			} else {
				s.agFeedback = "agy CLI requires sign-in. Complete login in terminal once, then close it."
			}
		}
	case AGSyncCLINotFound:
		if force || userInitiated {
			if zh {
				s.agFeedback = "未找到 agy CLI，请先安装 Antigravity CLI 或在设置中指定路径。"
			} else {
				s.agFeedback = "agy CLI not found. Install Antigravity CLI or set its path in Settings."
			}
		}
	case AGSyncFailed:
		if userInitiated || !s.agOfficial.HasSnapshot() {
			s.agFeedback = res.ErrorMsg
		}
		backoffs := []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second}
		if s.agTransientRetryAttempt < len(backoffs) {
			delay := backoffs[s.agTransientRetryAttempt]
			s.agTransientRetryAttempt++
			s.scheduleAGSilentRetryLocked(delay, true)
		}
	}
	s.mu.Unlock()
	s.notify()

	if res.Kind == AGSyncSynced {
		s.RefreshAntigravity(false)
	}
}

func (s *Store) scheduleAGSilentRetryLocked(delay time.Duration, force bool) {
	if s.ctx != nil && s.ctx.Err() != nil {
		return
	}
	if s.agRetryTimer != nil {
		s.agRetryTimer.Stop()
	}
	s.agRetryTimer = time.AfterFunc(delay, func() {
		s.syncAntigravityOfficial(force, false)
	})
}

// OnSystemWake waits 5 seconds after system sleep/wake for network/proxy readiness before syncing.
func (s *Store) OnSystemWake() {
	s.mu.Lock()
	enabled := s.prefs.AGOfficialEnabled
	s.agWakeGraceUntil = time.Now().Add(5 * time.Second)
	s.agTransientRetryAttempt = 0
	if enabled {
		s.scheduleAGSilentRetryLocked(5*time.Second, true)
	}
	s.mu.Unlock()
}

func (s *Store) InstallAGBridge() {
	s.mu.Lock()
	inst := s.agBridgeInstallerLocked()
	zh := s.prefs.IsChinese()
	s.mu.Unlock()

	st, err := inst.Install()
	s.mu.Lock()
	if err != nil {
		if zh {
			s.agFeedback = fmt.Sprintf("安装桥接配置失败：%v", err)
		} else {
			s.agFeedback = fmt.Sprintf("Install bridge failed: %v", err)
		}
	} else {
		s.agBridge = st
		if st.Kind == core.AGBridgeInstalledChained {
			if zh {
				s.agFeedback = "已安装 statusLine 链式桥接，保留原有自定义脚本。"
			} else {
				s.agFeedback = "Installed chained statusLine bridge preserving your script."
			}
		} else {
			if zh {
				s.agFeedback = "已安装 statusLine 桥接配置，下次运行 agy 时自动同步快照。"
			} else {
				s.agFeedback = "Installed statusLine bridge. Next agy session updates snapshot."
			}
		}
	}
	s.mu.Unlock()
	s.notify()
}

func (s *Store) UninstallAGBridge() {
	s.mu.Lock()
	inst := s.agBridgeInstallerLocked()
	zh := s.prefs.IsChinese()
	s.mu.Unlock()

	err := inst.Uninstall()
	s.mu.Lock()
	if err != nil {
		if zh {
			s.agFeedback = fmt.Sprintf("卸载失败：%v", err)
		} else {
			s.agFeedback = fmt.Sprintf("Uninstall failed: %v", err)
		}
	} else {
		s.agBridge = inst.Status()
		if zh {
			s.agFeedback = "已移除桥接配置并还原 settings.json。"
		} else {
			s.agFeedback = "Removed statusLine bridge and restored settings.json."
		}
	}
	s.mu.Unlock()
	s.notify()
}

func (s *Store) RebuildAGIndex() {
	go func() {
		s.mu.Lock()
		s.ensureAGLocked()
		s.agIndex.Reset()
		s.mu.Unlock()
		s.RefreshAntigravity(false)
	}()
}

func (s *Store) ForceQuitAntigravityProcess(task platform.ClaudeTask) {
	go func() {
		_ = platform.ForceQuitTask(task)
		time.Sleep(300 * time.Millisecond)
		procs := platform.ListAntigravityProcesses()
		s.mu.Lock()
		s.agProcs = procs
		s.mu.Unlock()
		s.notify()
	}()
}

// RefreshAntigravityLocal performs a lightweight local-only refresh (transcript index + snapshot file + processes)
// without triggering background CLI sync, used while the popover panel is open.
func (s *Store) RefreshAntigravityLocal() {
	s.mu.Lock()
	s.ensureAGLocked()
	idx := s.agIndex
	estimator := s.agQuotaEstimator
	detector := s.agRunningDetector
	inst := s.agBridgeInstallerLocked()
	customBrain := s.prefs.AGBrainDir
	customCLIDir := s.prefs.AGCLIConfigDir
	billingDay := s.prefs.AGBillingAnchorDay
	s.mu.Unlock()

	now := time.Now()
	official, local, execState, weeklyEst, activeEmail, isFiltered := s.computeAGReports(now, idx, estimator, inst.SnapshotPath(), billingDay)
	procs := platform.ListAntigravityProcesses()
	runningAgents := detectAGRunningAgentsFromProcs(detector, procs, customBrain, customCLIDir, now)

	s.mu.Lock()
	s.agOfficial = official
	s.agLocal = local
	s.agExecution = execState
	s.agWeeklyEstimate = weeklyEst
	s.agLocalFiltered = isFiltered
	s.syncAGFullWeekBasisLocked(official, local, weeklyEst, activeEmail)
	s.agProcs = procs
	s.agRunningAgents = runningAgents
	s.mu.Unlock()
	s.notify()
}

func (s *Store) SetAGExecutionForTest(exec core.AGExecutionState) {
	s.mu.Lock()
	s.agExecution = exec
	s.mu.Unlock()
	s.notify()
}

func (s *Store) SetAGRunningAgentsForTest(running core.AGRunningAgentSummary) {
	s.mu.Lock()
	s.agRunningAgents = running
	s.mu.Unlock()
	s.notify()
}

func (s *Store) LaunchAgyLogin() {
	s.mu.RLock()
	customCLI := s.prefs.AGAgyCLIPath
	inst := s.agBridgeInstallerLocked()
	ctx := s.ctx
	zh := s.prefs.IsChinese()
	s.mu.RUnlock()
	if ctx == nil {
		ctx = context.Background()
	}

	cliPath := platform.LocateAgyBinary(customCLI)
	LaunchAgyCLILogin(ctx, cliPath, inst.SnapshotPath(), func() {
		s.RefreshAntigravity(false)
	})

	s.mu.Lock()
	if cliPath != "" {
		if zh {
			s.agFeedback = "已打开终端启动 agy。完成登录后窗口将自动关闭并同步额度。"
		} else {
			s.agFeedback = "Opened terminal with agy. Once signed in, it closes and syncs automatically."
		}
	} else {
		if zh {
			s.agFeedback = "未检测到 agy CLI，请在终端提示中确认安装路径或在设置中指定。"
		} else {
			s.agFeedback = "agy CLI not found in PATH. Check installation or set path in Settings."
		}
	}
	s.mu.Unlock()
	s.notify()
}

func evaluateAGAlert(rep core.AGOfficialQuotaReport, enabled bool, zh bool) (key, title, body string) {
	if !enabled || !rep.HasSnapshot() || rep.IsStale {
		return "", "", ""
	}
	var target *core.AGQuotaBucketEval
	if rep.PrimaryFiveHour != nil && !rep.PrimaryFiveHour.IsResetElapsed {
		target = rep.PrimaryFiveHour
	} else if rep.PrimaryWeekly != nil && !rep.PrimaryWeekly.IsResetElapsed {
		target = rep.PrimaryWeekly
	}
	if target == nil {
		return "", "", ""
	}
	pct := target.UsedPercentInt()
	if pct >= 95 {
		key = target.BucketID + ":95"
		if zh {
			return key, "Antigravity 额度即将耗尽", fmt.Sprintf("%s 已使用 %d%%", core.AGBucketDisplayName(target.BucketID, target.WindowKind, true), pct)
		}
		return key, "Antigravity Quota Critical", fmt.Sprintf("%s reached %d%%", target.DisplayName, pct)
	}
	if target.IsOverPace() {
		key = target.BucketID + ":pace"
		if zh {
			return key, "Antigravity 用量超出安全线", fmt.Sprintf("%s 当前 %d%%（已超过安全配速）", core.AGBucketDisplayName(target.BucketID, target.WindowKind, true), pct)
		}
		return key, "Antigravity Over Safe Pace", fmt.Sprintf("%s is at %d%% (over pace)", target.DisplayName, pct)
	}
	return "", "", ""
}
