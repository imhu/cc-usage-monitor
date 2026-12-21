package service

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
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
	LocalReport                  core.AGLocalUsageReport
	OfficialReport               core.AGOfficialQuotaReport
	Execution                    core.AGExecutionState
	BridgeStatus                 core.AGBridgeStatus
	CLIBinaryPath                string
	Processes                    []platform.ClaudeTask
	RunningAgents                core.AGRunningAgentSummary
	SessionActivities            map[string]core.AGSessionActivitySnapshot
	CalibrationWeekGeminiCostUSD *float64
	ExternalSources              []core.AGExternalSourceEntry
	IsScanningExternalSources    bool
	ExternalScanFeedback         string
	ExternalScanFeedbackIsError  bool
	IsInspectingManualDir        bool
	ManualPickedPath             string
	ManualInspection             *core.AGDirectoryInspectionResult
	WeeklyQuotaEstimate          *core.AGQuotaCapacityEstimate
	IsRefreshing                 bool
	IsSyncing                    bool
	AuthRequired                 bool
	Feedback                     string
	BrainDir                     string
	HasBrainDir                  bool
	CLIConfigDir                 string
	SnapshotPath                 string
	SavedFullWeekCostUSD         float64
	SavedFullWeekTokens          int64
	ActiveEmail                  string
	SnapshotMismatchEmail        string
	HasMultipleAccounts          bool
	LocalAccountFiltered         bool
	RoutingReadEventKeys         map[string]bool
}

func agTranscriptSources(customBrain, customCLI string, externalEntries []core.AGExternalSourceEntry) []core.AGTranscriptSource {
	if strings.TrimSpace(customBrain) != "" {
		b := platform.AGBrainDir(customBrain)
		return []core.AGTranscriptSource{{
			BrainDir:                  b,
			ConversationsDir:          platform.AGDesktopConversationsDir(b),
			SourceID:                  "desktop",
			SourceKind:                core.AGSourceDesktop,
			IncludeInQuotaCalibration: true,
		}}
	}
	sources := []core.AGTranscriptSource{
		{
			BrainDir:                  platform.AGBrainDir(""),
			ConversationsDir:          platform.AGDesktopConversationsDir(""),
			SourceID:                  "desktop",
			SourceKind:                core.AGSourceDesktop,
			IncludeInQuotaCalibration: true,
		},
		{
			BrainDir:                  platform.AGCLIBrainDir(customCLI),
			ConversationsDir:          platform.AGCLIConversationsDir(customCLI),
			SourceID:                  "cli",
			SourceKind:                core.AGSourceCLI,
			IncludeInQuotaCalibration: true,
		},
	}
	for _, ext := range externalEntries {
		if ext.Status != core.AGExtStatusEnabled {
			continue
		}
		sources = append(sources, core.AGTranscriptSource{
			BrainDir:                  ext.BrainDir(),
			ConversationsDir:          ext.ConversationsDir(),
			SourceID:                  ext.ID,
			SourceKind:                core.AGSourceExternal,
			DisplayLabel:              ext.Label,
			IncludeInQuotaCalibration: ext.IncludeInQuotaCalibration,
		})
	}
	return sources
}

func agTranscriptSourcesKey(sources []core.AGTranscriptSource) string {
	var parts []string
	for _, s := range sources {
		parts = append(parts, fmt.Sprintf("%s|%s|%s|%s|%s|%t", s.BrainDir, s.ConversationsDir, s.SourceID, s.SourceKind, s.DisplayLabel, s.IncludeInQuotaCalibration))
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
	if s.agTopologyStore == nil {
		topoPath := ""
		if strings.TrimSpace(s.dataDir) != "" {
			topoPath = filepath.Join(s.dataDir, "usage-monitor-topology-v1.json")
		}
		s.agTopologyStore = core.NewAGTopologyStore(topoPath)
	}
	if s.agAttributionStore == nil {
		attrPath := ""
		if strings.TrimSpace(s.dataDir) != "" {
			attrPath = filepath.Join(s.dataDir, "usage-monitor-attribution-v1.json")
		}
		s.agAttributionStore = core.NewAGSourceAttributionStore(attrPath)
	}
	if s.agExternalSources == nil {
		srcPath := ""
		if strings.TrimSpace(s.dataDir) != "" {
			srcPath = filepath.Join(s.dataDir, "usage-monitor-sources-v1.json")
		}
		s.agExternalSources = core.NewAGExternalSourceStore(srcPath, platform.AGDefaultExcludedRoots(s.prefs.AGCLIConfigDir))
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
	if s.agCatalogUpdater == nil {
		catPath := ""
		if strings.TrimSpace(s.dataDir) != "" {
			catPath = filepath.Join(s.dataDir, "usage-monitor-pricing-catalog-v1.json")
		}
		remoteEnabled := strings.TrimSpace(s.prefs.AGBrainDir) == ""
		s.agCatalogUpdater = core.NewAGPricingCatalogUpdater(core.AGCatalogUpdaterOptions{
			CachePath:            catPath,
			RemoteRefreshEnabled: &remoteEnabled,
		})
		if remoteEnabled {
			s.agCatalogUpdater.LoadCachedIfNewer(time.Now())
		}
	}
	if s.prefs.AGRoutingAlertsEnabledAt <= 0 || math.IsNaN(s.prefs.AGRoutingAlertsEnabledAt) || math.IsInf(s.prefs.AGRoutingAlertsEnabledAt, 0) {
		s.prefs.AGRoutingAlertsEnabledAt = float64(time.Now().Unix())
		if s.prefsPath != "" {
			_ = core.SavePreferences(s.prefsPath, s.prefs)
		}
	}
	var enabledExt []core.AGExternalSourceEntry
	if strings.TrimSpace(s.prefs.AGBrainDir) == "" {
		enabledExt = s.agExternalSources.EnabledEntries()
	}
	sources := agTranscriptSources(s.prefs.AGBrainDir, s.prefs.AGCLIConfigDir, enabledExt)
	srcKey := agTranscriptSourcesKey(sources)
	if s.agIndex == nil {
		s.agIndex = core.NewAGTranscriptIndexWithSources(sources)
		s.agIndex.SetLedger(s.agLedger)
		s.agIndex.SetAttributionStore(s.agAttributionStore)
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
	if s.agCatalogUpdater == nil {
		catPath := ""
		if strings.TrimSpace(s.dataDir) != "" {
			catPath = filepath.Join(s.dataDir, "usage-monitor-pricing-catalog-v1.json")
		}
		remoteEnabled := strings.TrimSpace(s.prefs.AGBrainDir) == ""
		s.agCatalogUpdater = core.NewAGPricingCatalogUpdater(core.AGCatalogUpdaterOptions{
			CachePath:            catPath,
			RemoteRefreshEnabled: &remoteEnabled,
		})
		if remoteEnabled {
			s.agCatalogUpdater.LoadCachedIfNewer(time.Now())
		}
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
	var calWeekGemini *float64
	if s.agHasCalWeekGeminiCost {
		v := s.agCalWeekGeminiCostUSD
		calWeekGemini = &v
	}
	var extSources []core.AGExternalSourceEntry
	if s.agExternalSources != nil {
		extSources = s.agExternalSources.Snapshot()
	}
	var manualInsp *core.AGDirectoryInspectionResult
	if s.agManualInspection != nil {
		cp := *s.agManualInspection
		cp.Candidates = append([]core.AGDiscoveredExternalSource(nil), cp.Candidates...)
		manualInsp = &cp
	}

	prunedRead := core.PruneAGRoutingReadAt(s.pstate.AGRoutingReadAt, time.Now())
	readKeySet := make(map[string]bool, len(prunedRead))
	for k := range prunedRead {
		readKeySet[k] = true
	}

	return AGViewState{
		LocalReport:                  s.agLocal,
		OfficialReport:               s.agOfficial,
		Execution:                    s.agExecution,
		BridgeStatus:                 s.agBridge,
		CLIBinaryPath:                s.agCLIPath,
		Processes:                    procs,
		RunningAgents:                s.agRunningAgents,
		SessionActivities:            maps.Clone(s.agSessionActivities),
		CalibrationWeekGeminiCostUSD: calWeekGemini,
		ExternalSources:              extSources,
		IsScanningExternalSources:    s.agIsScanningExt,
		ExternalScanFeedback:         s.agExtScanFeedback,
		ExternalScanFeedbackIsError:  s.agExtScanFeedbackErr,
		IsInspectingManualDir:        s.agIsInspectingManual,
		ManualPickedPath:             s.agManualPickedPath,
		ManualInspection:             manualInsp,
		WeeklyQuotaEstimate:          weeklyEst,
		IsRefreshing:                 s.agRefreshing,
		IsSyncing:                    s.agSyncing,
		AuthRequired:                 s.agAuthRequired,
		Feedback:                     s.agFeedback,
		BrainDir:                     brainDir,
		HasBrainDir:                  brainErr == nil,
		CLIConfigDir:                 cliDir,
		SnapshotPath:                 snapPath,
		SavedFullWeekCostUSD:         savedCost,
		SavedFullWeekTokens:          savedToks,
		ActiveEmail:                  s.agActiveEmailLocked(),
		SnapshotMismatchEmail:        s.agSnapshotMismatchEmail,
		HasMultipleAccounts:          s.pstate.AGTimeline.HasMultipleAccounts(),
		LocalAccountFiltered:         s.agLocalFiltered,
		RoutingReadEventKeys:         readKeySet,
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

func (s *Store) agAppStoragePathLocked() string {
	if strings.TrimSpace(s.agAppStoragePathOverride) != "" {
		return s.agAppStoragePathOverride
	}
	if strings.TrimSpace(s.agCredScopePathOverride) != "" {
		return filepath.Join(filepath.Dir(s.agCredScopePathOverride), "app_storage.json")
	}
	return platform.AGDesktopAppStorageFile()
}

func readAGDesktopAccountEmail(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() <= 0 || info.Size() > 8<<20 {
		return ""
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var payload struct {
		LastLoginUsername string `json:"agy.onboarding.lastLoginUsername"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	email := core.NormalizeAGEmail(payload.LastLoginUsername)
	if !strings.Contains(email, "@") {
		return ""
	}
	return email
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
	s.scanAGExternalSourcesSilently()
	s.RefreshAntigravity(false)
	s.mu.RLock()
	enabled := s.prefs.AGOfficialEnabled
	s.mu.RUnlock()
	if enabled {
		s.SyncAntigravityOfficial(false)
	}
	go s.runAGScheduler()
	go s.startAGWatchers()
	go s.startAGCatalogRefresh()
}

func (s *Store) startAGCatalogRefresh() {
	s.mu.RLock()
	ctx := s.ctx
	customBrain := strings.TrimSpace(s.prefs.AGBrainDir)
	s.mu.RUnlock()
	if customBrain != "" || ctx == nil {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(3 * time.Second):
	}
	s.RefreshAGPricingCatalogIfStale()
}

func (s *Store) RefreshAGPricingCatalogIfStale() {
	s.mu.Lock()
	s.ensureAGLocked()
	updater := s.agCatalogUpdater
	proxyURL := s.effectiveProxyLocked()
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Unlock()
	if updater == nil {
		return
	}
	activated, err := updater.RefreshIfStale(ctx, proxyURL, time.Now())
	if err == nil && activated {
		s.RefreshAntigravityLocal()
	}
}

func (s *Store) MarkAGRoutingEventsRead(keys []string) {
	if len(keys) == 0 {
		return
	}
	s.mu.Lock()
	s.pstate.AGRoutingReadAt = core.MarkAGRoutingEventsRead(s.pstate.AGRoutingReadAt, keys, time.Now())
	s.savePersistedStateLocked()
	s.mu.Unlock()
	s.notify()
}

func (s *Store) scanAGExternalSourcesSilently() {
	s.mu.Lock()
	s.ensureAGLocked()
	customBrain := strings.TrimSpace(s.prefs.AGBrainDir)
	customCLI := s.prefs.AGCLIConfigDir
	extStore := s.agExternalSources
	s.mu.Unlock()
	if customBrain != "" || extStore == nil {
		return
	}
	now := time.Now()
	excluded := platform.AGDefaultExcludedRoots(customCLI)
	known := core.DiscoverKnownAGSources(platform.HomeDir(), excluded)
	added := false
	for _, cand := range known {
		if entry := extStore.RegisterDiscovered(cand.RootPath, cand.Label, cand.DiscoveredBy, now); entry != nil {
			added = true
		}
	}
	if added {
		s.applyAGExternalSourceStoreUpdateLockedSafe()
	}
}

func (s *Store) applyAGExternalSourceStoreUpdateLockedSafe() {
	s.mu.Lock()
	s.ensureAGLocked()
	ctx := s.ctx
	s.mu.Unlock()
	if ctx != nil {
		go s.startAGWatchers()
	}
	s.notify()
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
			go s.RefreshAGPricingCatalogIfStale()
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
	if s.agCatalogUpdater == nil {
		catPath := ""
		if strings.TrimSpace(s.dataDir) != "" {
			catPath = filepath.Join(s.dataDir, "usage-monitor-pricing-catalog-v1.json")
		}
		remoteEnabled := strings.TrimSpace(s.prefs.AGBrainDir) == ""
		s.agCatalogUpdater = core.NewAGPricingCatalogUpdater(core.AGCatalogUpdaterOptions{
			CachePath:            catPath,
			RemoteRefreshEnabled: &remoteEnabled,
		})
		if remoteEnabled {
			s.agCatalogUpdater.LoadCachedIfNewer(time.Now())
		}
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
	if strings.TrimSpace(s.prefs.AGBrainDir) == "" {
		s.mu.RLock()
		var extDirs []string
		if s.agExternalSources != nil {
			for _, e := range s.agExternalSources.EnabledEntries() {
				extDirs = append(extDirs, e.BrainDir())
			}
		}
		s.mu.RUnlock()
		for _, bd := range extDirs {
			if _, err := os.Stat(bd); err == nil {
				dirCopy := bd
				go s.watchDir(wctx, dirCopy, true, func() {
					s.RefreshAntigravity(false)
				})
			}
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

	go s.RefreshAntigravityLocal()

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

func (s *Store) computeAGReports(
	now time.Time,
	idx *core.AGTranscriptIndex,
	topoStore *core.AGTopologyStore,
	detector *core.AGRunningAgentDetector,
	estimator *core.AGQuotaEstimator,
	procs []platform.ClaudeTask,
	enabledExternal []core.AGExternalSourceEntry,
	customBrain, customCLI, snapPath, credScopePath, appStoragePath string,
	billingDay int,
) (
	official core.AGOfficialQuotaReport,
	local core.AGLocalUsageReport,
	execState core.AGExecutionState,
	runningAgents core.AGRunningAgentSummary,
	sessionActivities map[string]core.AGSessionActivitySnapshot,
	calWeekGeminiCost float64,
	hasCalWeekGemini bool,
	weeklyEst *core.AGQuotaCapacityEstimate,
	activeEmail string,
	filtered bool,
	snapshotMismatchEmail string,
) {
	snap := core.LoadAGSnapshot(snapPath)
	official = core.EvaluateAGQuota(snap, now)

	desktopEmail := readAGDesktopAccountEmail(appStoragePath)
	snapEmail := core.NormalizeAGEmail(official.Email)
	credMod, hasCredMod := readAGCredScopeModTime(credScopePath)
	if desktopEmail != "" {
		if snapEmail != "" && desktopEmail != snapEmail && hasCredMod &&
			(official.SnapshotCapturedAt == nil || credMod.After(*official.SnapshotCapturedAt)) {
			snapshotMismatchEmail = snapEmail
			official = core.AGOfficialQuotaReport{Email: desktopEmail}
		} else if snapEmail == "" {
			official.Email = desktopEmail
		}
	}

	var fiveHourReset, weeklyReset *time.Time
	if official.PrimaryFiveHour != nil {
		fiveHourReset = official.PrimaryFiveHour.ResetTime
	}
	if official.PrimaryWeekly != nil {
		weeklyReset = official.PrimaryWeekly.ResetTime
	}

	runningAgents = detectAGRunningAgentsFromProcs(detector, procs, customBrain, customCLI, enabledExternal, now)
	deskDBPaths := platform.AGDesktopSummaryDBPaths(customBrain)
	cliDBPath := platform.AGCLISummaryDBPath(customCLI)

	var extDBPaths []string
	if strings.TrimSpace(customBrain) == "" {
		for _, e := range enabledExternal {
			extDBPaths = append(extDBPaths, e.SummaryDBPath())
		}
	}
	convTitles := map[string]string{}
	if detector != nil {
		convTitles = detector.LoadKnownTitles(deskDBPaths, cliDBPath, extDBPaths)
	}
	for _, a := range runningAgents.AllAgents() {
		if a.ID != "" && strings.TrimSpace(a.Title) != "" && convTitles[a.ID] == "" {
			convTitles[a.ID] = a.Title
		}
	}

	activeCatalog := core.DefaultAGCatalogRegistry.Current()
	scan := idx.RefreshDetailedWithCatalog(activeCatalog)
	toolActivity := idx.ToolActivitySnapshot(now)
	evidenceByConv, evRev := idx.TelemetryEvidenceSnapshot()
	switchSigs := idx.TurnSwitchSignalsSnapshot()

	var rawTopoRows []core.AGRawTopologyRow
	if detector != nil {
		rawTopoRows = detector.LoadTopologyRows(deskDBPaths, cliDBPath, extDBPaths)
	}
	rawTopoRows = core.MergeAGDerivedParentRows(rawTopoRows, idx.DerivedParentSnapshot())
	var persistedTopo map[string]core.AGPersistedTopologyEntry
	if topoStore != nil {
		persistedTopo = topoStore.Snapshot()
	}
	swarmIDs := core.LoadAGSwarmCoordinatorIDs(idx.BrainDirs(), rawTopoRows, persistedTopo)
	var topology map[string]core.AGTopologyNode
	if topoStore != nil {
		topology = topoStore.MergeAndPersist(rawTopoRows, swarmIDs, now, false)
	} else {
		topology, _ = core.ResolveMergedAGTopology(rawTopoRows, swarmIDs, nil)
	}

	localExec := idx.ExecutionState(now)
	execState = core.EvaluateAGExecution(localExec, official, now)

	s.mu.Lock()
	activeEmail, _ = s.applyAGAccountStateLocked(official, now)
	includeAll := s.prefs.AGSpendAllAccounts
	filteredRecs, filteredConvCount, isFiltered := s.pstate.AGTimeline.FilterRecords(scan.Records, activeEmail, includeAll)
	if !isFiltered {
		filteredConvCount = scan.ConversationCount
	}
	filteredCalRecs := scan.CalibrationEligibleRecords
	if isFiltered {
		filteredCalRecs, _, _ = s.pstate.AGTimeline.FilterRecords(scan.CalibrationEligibleRecords, activeEmail, includeAll)
	}
	fbCost, fbToks := s.agSavedFullWeekForEmailLocked(activeEmail)
	s.mu.Unlock()

	local = core.AggregateAGUsageFull(
		filteredRecs,
		filteredConvCount,
		now,
		fiveHourReset,
		weeklyReset,
		billingDay,
		core.AGAggregateOptions{
			Topology:               topology,
			EvidenceByConv:         evidenceByConv,
			SwitchSignalsByConv:    switchSigs,
			EvidenceRevision:       evRev,
			ConversationTitles:     convTitles,
			IncludeRoutingAnalysis: true,
			Catalog:                activeCatalog,
		},
	)
	sessionActivities = core.BuildAGSessionActivitiesWithCatalog(filteredRecs, topology, toolActivity, local.SessionRoutingHealth, now, activeCatalog)

	if len(filteredCalRecs) == len(filteredRecs) {
		calWeekGeminiCost = local.Week.GeminiCostUSD
		hasCalWeekGemini = true
	} else {
		calLocal := core.AggregateAGUsageFull(
			filteredCalRecs,
			filteredConvCount,
			now,
			fiveHourReset,
			weeklyReset,
			billingDay,
			core.AGAggregateOptions{IncludeRoutingAnalysis: false},
		)
		calWeekGeminiCost = calLocal.Week.GeminiCostUSD
		hasCalWeekGemini = true
	}

	if estimator != nil {
		geminiWeek := core.SummarizeAGGeminiWeekUntil(filteredCalRecs, now, weeklyReset, official.SnapshotCapturedAt)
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
	return official, local, execState, runningAgents, sessionActivities, calWeekGeminiCost, hasCalWeekGemini, weeklyEst, activeEmail, isFiltered, snapshotMismatchEmail
}

func detectAGRunningAgentsFromProcs(detector *core.AGRunningAgentDetector, procs []platform.ClaudeTask, customBrain, customCLI string, enabledExternal []core.AGExternalSourceEntry, now time.Time) core.AGRunningAgentSummary {
	desktopAlive, cliAlive := false, false
	for _, p := range procs {
		switch p.Name {
		case "Antigravity", "Language Server":
			desktopAlive = true
		case "agy CLI":
			if strings.TrimSpace(p.IsolatedDataRoot) == "" {
				cliAlive = true
			}
		}
	}

	var extSpecs []core.AGExternalAgentDBSpec
	if strings.TrimSpace(customBrain) == "" {
		for _, ext := range enabledExternal {
			alive := false
			for _, p := range procs {
				if p.Name == "agy CLI" && strings.TrimSpace(p.IsolatedDataRoot) != "" &&
					core.AGPathsEqual(p.IsolatedDataRoot, ext.RootPath) {
					alive = true
					break
				}
			}
			extSpecs = append(extSpecs, core.AGExternalAgentDBSpec{
				SourceID:     ext.ID,
				Label:        ext.Label,
				DatabasePath: ext.SummaryDBPath(),
				ProcessAlive: alive,
			})
		}
	}

	deskDBs := platform.AGDesktopSummaryDBPaths(customBrain)
	cliDB := platform.AGCLISummaryDBPath(customCLI)
	if detector == nil {
		detector = core.NewAGRunningAgentDetector()
	}
	return detector.DetectMulti(deskDBs, cliDB, desktopAlive, cliAlive, extSpecs, now)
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
	now := time.Now()
	procs := platform.ListAntigravityProcesses()

	s.mu.Lock()
	s.ensureAGLocked()
	customCLI := s.prefs.AGAgyCLIPath
	customBrain := s.prefs.AGBrainDir
	customCLIDir := s.prefs.AGCLIConfigDir
	billingDay := s.prefs.AGBillingAnchorDay
	enabled := s.prefs.AGOfficialEnabled
	extStore := s.agExternalSources
	runProcDiscovery := strings.TrimSpace(customBrain) == "" &&
		extStore != nil &&
		(s.agLastProcDiscoveryAt.IsZero() || now.Sub(s.agLastProcDiscoveryAt) >= 15*time.Second)
	if runProcDiscovery {
		s.agLastProcDiscoveryAt = now
	}
	s.agRefreshing = true
	s.mu.Unlock()
	s.notify()

	if runProcDiscovery {
		addedFromProcs := false
		for _, p := range procs {
			if p.Name == "agy CLI" && strings.TrimSpace(p.IsolatedDataRoot) != "" {
				lbl := p.IsolatedSourceLabel
				if lbl == "" {
					lbl, _ = core.InferAGSourceLabelAndDiscoverer(p.IsolatedDataRoot)
				}
				if entry := extStore.RegisterDiscovered(p.IsolatedDataRoot, lbl, "agy-process", now); entry != nil {
					addedFromProcs = true
				}
			}
		}
		if addedFromProcs {
			s.mu.Lock()
			s.ensureAGLocked()
			ctx := s.ctx
			s.mu.Unlock()
			if ctx != nil {
				go s.startAGWatchers()
			}
		}
	}

	s.mu.Lock()
	idx := s.agIndex
	topoStore := s.agTopologyStore
	estimator := s.agQuotaEstimator
	detector := s.agRunningDetector
	inst := s.agBridgeInstallerLocked()
	credScopePath := s.agCredScopePathLocked()
	appStoragePath := s.agAppStoragePathLocked()
	var enabledExt []core.AGExternalSourceEntry
	if strings.TrimSpace(customBrain) == "" && s.agExternalSources != nil {
		enabledExt = s.agExternalSources.EnabledEntries()
	}
	s.mu.Unlock()

	bridgeStatus := inst.Status()
	cliPath := platform.LocateAgyBinary(customCLI)
	official, local, execState, runningAgents, sessionActivities, calWeekGem, hasCalWeekGem, weeklyEst, activeEmail, isFiltered, mismatchEmail := s.computeAGReports(
		now, idx, topoStore, detector, estimator, procs, enabledExt, customBrain, customCLIDir, inst.SnapshotPath(), credScopePath, appStoragePath, billingDay,
	)

	s.mu.Lock()
	s.agBridge = bridgeStatus
	s.agCLIPath = cliPath
	s.agOfficial = official
	s.agSnapshotMismatchEmail = mismatchEmail
	s.agLocal = local
	s.agExecution = execState
	s.agWeeklyEstimate = weeklyEst
	s.agLocalFiltered = isFiltered
	s.syncAGFullWeekBasisLocked(official, local, weeklyEst, activeEmail)
	s.agProcs = procs
	s.agRunningAgents = runningAgents
	s.agSessionActivities = sessionActivities
	s.agCalWeekGeminiCostUSD = calWeekGem
	s.agHasCalWeekGeminiCost = hasCalWeekGem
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

	routingItems, updatedSentAt := core.EvaluateAGRoutingAlerts(
		local.HardRoutingAlertCandidates,
		s.prefs.AGEnableRoutingAlerts(),
		s.prefs.AGRoutingAlertsEnabledAt,
		s.pstate.AGRoutingSentAt,
		now,
	)
	if !agSentAtMapsEqual(s.pstate.AGRoutingSentAt, updatedSentAt) {
		s.pstate.AGRoutingSentAt = updatedSentAt
		s.savePersistedStateLocked()
	}
	toastFn := s.notifyToastFn
	s.mu.Unlock()
	s.notify()

	if alertKey != "" {
		go func(t, b string) {
			if toastFn != nil {
				toastFn(t, b)
			} else {
				_ = mygo.NewNotification(mygo.NotificationOptions{Title: t, Body: b}).Show()
			}
		}(alertTitle, alertBody)
	}
	for _, ri := range routingItems {
		title, body := ri.TitleEn, ri.BodyEn
		if zh {
			title, body = ri.TitleZh, ri.BodyZh
		}
		go func(t, b string) {
			if toastFn != nil {
				toastFn(t, b)
			} else {
				_ = mygo.NewNotification(mygo.NotificationOptions{Title: t, Body: b}).Show()
			}
		}(title, body)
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
		hasKnownAccount := s.agOfficial.HasSnapshot() && len(s.agOfficial.Buckets) > 0 && strings.TrimSpace(s.agOfficial.Email) != ""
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
	now := time.Now()
	procs := platform.ListAntigravityProcesses()

	s.mu.Lock()
	s.ensureAGLocked()
	idx := s.agIndex
	topoStore := s.agTopologyStore
	estimator := s.agQuotaEstimator
	detector := s.agRunningDetector
	inst := s.agBridgeInstallerLocked()
	credScopePath := s.agCredScopePathLocked()
	appStoragePath := s.agAppStoragePathLocked()
	customBrain := s.prefs.AGBrainDir
	customCLIDir := s.prefs.AGCLIConfigDir
	billingDay := s.prefs.AGBillingAnchorDay
	var enabledExt []core.AGExternalSourceEntry
	if strings.TrimSpace(customBrain) == "" && s.agExternalSources != nil {
		enabledExt = s.agExternalSources.EnabledEntries()
	}
	s.mu.Unlock()

	official, local, execState, runningAgents, sessionActivities, calWeekGem, hasCalWeekGem, weeklyEst, activeEmail, isFiltered, mismatchEmail := s.computeAGReports(
		now, idx, topoStore, detector, estimator, procs, enabledExt, customBrain, customCLIDir, inst.SnapshotPath(), credScopePath, appStoragePath, billingDay,
	)

	s.mu.Lock()
	s.agOfficial = official
	s.agSnapshotMismatchEmail = mismatchEmail
	s.agLocal = local
	s.agExecution = execState
	s.agWeeklyEstimate = weeklyEst
	s.agLocalFiltered = isFiltered
	s.syncAGFullWeekBasisLocked(official, local, weeklyEst, activeEmail)
	s.agProcs = procs
	s.agRunningAgents = runningAgents
	s.agSessionActivities = sessionActivities
	s.agCalWeekGeminiCostUSD = calWeekGem
	s.agHasCalWeekGeminiCost = hasCalWeekGem
	s.mu.Unlock()
	s.notify()
}

func agSentAtMapsEqual(a, b map[string]float64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

func (s *Store) ScanAGExternalSourcesNow() {
	go func() {
		s.mu.Lock()
		if s.agIsScanningExt {
			s.mu.Unlock()
			return
		}
		s.ensureAGLocked()
		s.agIsScanningExt = true
		s.agExtScanFeedback = ""
		s.agExtScanFeedbackErr = false
		customCLI := s.prefs.AGCLIConfigDir
		extStore := s.agExternalSources
		zh := s.prefs.IsChinese()
		s.mu.Unlock()
		s.notify()

		now := time.Now()
		procs := platform.ListAntigravityProcesses()
		excluded := platform.AGDefaultExcludedRoots(customCLI)
		known := core.DiscoverKnownAGSources(platform.HomeDir(), excluded)

		addedCount := 0
		for _, p := range procs {
			if p.Name == "agy CLI" && strings.TrimSpace(p.IsolatedDataRoot) != "" {
				lbl := p.IsolatedSourceLabel
				if lbl == "" {
					lbl, _ = core.InferAGSourceLabelAndDiscoverer(p.IsolatedDataRoot)
				}
				if extStore.RegisterDiscovered(p.IsolatedDataRoot, lbl, "agy-process", now) != nil {
					addedCount++
				}
			}
		}
		for _, cand := range known {
			if extStore.RegisterDiscovered(cand.RootPath, cand.Label, cand.DiscoveredBy, now) != nil {
				addedCount++
			}
		}

		ignoredCnt := extStore.IgnoredCount()
		var fb string
		if addedCount > 0 {
			if zh {
				fb = fmt.Sprintf("已自动加入 %d 个外部工具数据目录，可在下方单独关闭或移除。", addedCount)
			} else {
				fb = fmt.Sprintf("Added %d external data directory(s). Disable or remove individually below.", addedCount)
			}
		} else if ignoredCnt > 0 {
			if zh {
				fb = fmt.Sprintf("暂未发现新的第三方目录（已移除的 %d 处目录需通过「添加目录…」重新加入）。", ignoredCnt)
			} else {
				fb = fmt.Sprintf("No new folders found (%d previously removed path(s) require Add folder… to restore).", ignoredCnt)
			}
		} else {
			if zh {
				fb = "暂未发现新的第三方数据目录。不确定路径时，可先在外部工具里发起一次对话，再点击此处重扫。"
			} else {
				fb = "No new external directories found. Tip: start a conversation in your external tool first, then scan again."
			}
		}

		s.mu.Lock()
		s.agIsScanningExt = false
		s.agExtScanFeedback = fb
		s.agExtScanFeedbackErr = false
		s.ensureAGLocked()
		s.mu.Unlock()
		if addedCount > 0 {
			go s.startAGWatchers()
			s.RefreshAntigravityLocal()
		} else {
			s.notify()
		}
	}()
}

func (s *Store) InspectAGManualDirectory(rawPath string) {
	go func() {
		s.mu.Lock()
		s.ensureAGLocked()
		s.agIsInspectingManual = true
		s.agManualPickedPath = rawPath
		s.agManualInspection = nil
		s.agExtScanFeedback = ""
		s.agExtScanFeedbackErr = false
		customCLI := s.prefs.AGCLIConfigDir
		s.mu.Unlock()
		s.notify()

		res := core.InspectAGDirectory(rawPath, platform.AGDefaultExcludedRoots(customCLI))

		s.mu.Lock()
		s.agIsInspectingManual = false
		s.agManualInspection = &res
		s.mu.Unlock()
		s.notify()
	}()
}

func (s *Store) ClearAGManualInspection() {
	s.mu.Lock()
	s.agIsInspectingManual = false
	s.agManualPickedPath = ""
	s.agManualInspection = nil
	s.mu.Unlock()
	s.notify()
}

func (s *Store) AddAGManualExternalSource(rootPath, label string, includeInCal bool) {
	go func() {
		s.mu.Lock()
		s.ensureAGLocked()
		extStore := s.agExternalSources
		zh := s.prefs.IsChinese()
		s.mu.Unlock()

		outcome, entry, err := extStore.AddOrUpdateManual(rootPath, label, includeInCal, time.Now())
		s.mu.Lock()
		switch outcome {
		case core.AGManualSourceAdded:
			s.agIsInspectingManual = false
			s.agManualPickedPath = ""
			s.agManualInspection = nil
			s.agExtScanFeedbackErr = false
			if zh {
				s.agExtScanFeedback = fmt.Sprintf("已添加「%s」并纳入本地统计。", entry.Label)
			} else {
				s.agExtScanFeedback = fmt.Sprintf("Added %q to local usage tracking.", entry.Label)
			}
			s.ensureAGLocked()
		case core.AGManualSourceReactivated:
			s.agIsInspectingManual = false
			s.agManualPickedPath = ""
			s.agManualInspection = nil
			s.agExtScanFeedbackErr = false
			if zh {
				s.agExtScanFeedback = fmt.Sprintf("已更新并重新启用「%s」。", entry.Label)
			} else {
				s.agExtScanFeedback = fmt.Sprintf("Updated and re-enabled %q.", entry.Label)
			}
			s.ensureAGLocked()
		default:
			s.agExtScanFeedbackErr = true
			if err != nil {
				s.agExtScanFeedback = err.Error()
			} else if zh {
				s.agExtScanFeedback = "无法添加该目录。"
			} else {
				s.agExtScanFeedback = "Could not add directory."
			}
		}
		s.mu.Unlock()
		if outcome != core.AGManualSourceRejected {
			go s.startAGWatchers()
			s.RefreshAntigravityLocal()
		} else {
			s.notify()
		}
	}()
}

func (s *Store) SetAGExternalSourceEnabled(id string, on bool) {
	go func() {
		s.mu.Lock()
		s.ensureAGLocked()
		changed := s.agExternalSources.SetEnabled(id, on, time.Now())
		if changed {
			s.ensureAGLocked()
		}
		s.mu.Unlock()
		if changed {
			go s.startAGWatchers()
			s.RefreshAntigravityLocal()
		}
	}()
}

func (s *Store) RenameAGExternalSource(id, label string) {
	go func() {
		s.mu.Lock()
		s.ensureAGLocked()
		changed := s.agExternalSources.Rename(id, label, time.Now())
		if changed {
			s.ensureAGLocked()
		}
		s.mu.Unlock()
		if changed {
			s.RefreshAntigravityLocal()
		}
	}()
}

func (s *Store) SetAGExternalSourceCalibration(id string, include bool) {
	go func() {
		s.mu.Lock()
		s.ensureAGLocked()
		changed := s.agExternalSources.SetIncludeInCalibration(id, include, time.Now())
		if changed {
			s.ensureAGLocked()
		}
		s.mu.Unlock()
		if changed {
			s.RefreshAntigravityLocal()
		}
	}()
}

func (s *Store) RemoveAGExternalSource(id string) {
	go func() {
		s.mu.Lock()
		s.ensureAGLocked()
		changed := s.agExternalSources.Remove(id, true, time.Now())
		if changed {
			s.ensureAGLocked()
		}
		s.mu.Unlock()
		if changed {
			go s.startAGWatchers()
			s.RefreshAntigravityLocal()
		}
	}()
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
