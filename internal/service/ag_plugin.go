package service

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ccmonitor/internal/core"
	"ccmonitor/internal/platform"
)

type AGPluginStatusKind int

const (
	AGPluginIdle AGPluginStatusKind = iota
	AGPluginChecking
	AGPluginDownloading
	AGPluginVerifying
	AGPluginInstalling
	AGPluginUninstalling
	AGPluginDone
	AGPluginError
)

type AGPluginViewState struct {
	Status               AGPluginStatusKind
	Installed            bool
	InstalledVersion     string
	LatestVersion        string
	HasUpdate            bool
	InstallDir           string
	NodeAvailable        bool
	NodeVersion          string
	NodeMajor            int
	NodePath             string
	ConfiguredNodePath   string
	ConfiguredNodeBroken bool
	Message              string
}

func (s *Store) agPluginDirLocked() string {
	if strings.TrimSpace(s.agPluginDirOverride) != "" {
		return s.agPluginDirOverride
	}
	return platform.AGPluginInstallDir()
}

func (s *Store) agPluginViewStateLocked() AGPluginViewState {
	hasUpd := s.agPluginInstalled &&
		strings.TrimSpace(s.agPluginLatestVer) != "" &&
		core.IsNewerVersion(s.agPluginInstalledVer, s.agPluginLatestVer)
	return AGPluginViewState{
		Status:               s.agPluginStatus,
		Installed:            s.agPluginInstalled,
		InstalledVersion:     s.agPluginInstalledVer,
		LatestVersion:        s.agPluginLatestVer,
		HasUpdate:            hasUpd,
		InstallDir:           s.agPluginDirLocked(),
		NodeAvailable:        s.agPluginNodeOK,
		NodeVersion:          s.agPluginNodeVer,
		NodeMajor:            s.agPluginNodeMajor,
		NodePath:             s.agPluginNodePath,
		ConfiguredNodePath:   s.agPluginConfiguredNode,
		ConfiguredNodeBroken: s.agPluginConfiguredBroken,
		Message:              s.agPluginMessage,
	}
}

// RefreshAGPluginStatus inspects the local plugin install directory & Node.js runtime.
func (s *Store) RefreshAGPluginStatus() {
	go func() {
		s.mu.RLock()
		dir := s.agPluginDirLocked()
		s.mu.RUnlock()

		ver, ok := core.ReadInstalledAGPlugin(dir)
		nodePath, nodeVer, nodeMaj, nodeOK := core.LocateNodeBinary()
		var cfgNode string
		var cfgBroken bool
		if ok {
			cfgNode, cfgBroken = core.ReadAGPluginConfiguredNode(dir)
		}

		s.mu.Lock()
		s.agPluginInstalled = ok
		s.agPluginInstalledVer = ver
		s.agPluginNodeOK = nodeOK
		s.agPluginNodeVer = nodeVer
		s.agPluginNodeMajor = nodeMaj
		s.agPluginNodePath = nodePath
		s.agPluginConfiguredNode = cfgNode
		s.agPluginConfiguredBroken = cfgBroken
		s.mu.Unlock()
		s.notify()
	}()
}

// InstallOrUpdateAGPlugin downloads, SHA-256 verifies, and atomically installs
// cassianpan/antigravity-usage-monitor's official cross-platform MCP App plugin.
func (s *Store) InstallOrUpdateAGPlugin() {
	go s.runInstallOrUpdateAGPlugin()
}

// UninstallAGPlugin removes the plugin install folder and plugin_data caches safely.
func (s *Store) UninstallAGPlugin() {
	go s.runUninstallAGPlugin()
}

// SetAGPluginCollapsedPeakCost updates the collapsed peak cost display preference
// and syncs it to any installed plugin preferences.json files.
func (s *Store) SetAGPluginCollapsedPeakCost(show bool) {
	v := show
	s.UpdatePrefs(func(p *core.Preferences) {
		p.AGPluginShowCollapsedPeak = &v
	})
	var dirs []string
	s.mu.RLock()
	override := strings.TrimSpace(s.agPluginDirOverride)
	s.mu.RUnlock()
	if override == "" {
		dirs = platform.AGPluginDataDirs()
	}
	if len(dirs) > 0 {
		core.SyncAGPluginCollapsedPeakPref(dirs, show, time.Now())
	}
}

func (s *Store) runInstallOrUpdateAGPlugin() {
	s.mu.Lock()
	switch s.agPluginStatus {
	case AGPluginChecking, AGPluginDownloading, AGPluginVerifying, AGPluginInstalling, AGPluginUninstalling:
		s.mu.Unlock()
		return
	}
	proxyURL := s.effectiveProxyLocked()
	zh := s.prefs.IsChinese()
	installDir := s.agPluginDirLocked()
	customCLI := s.prefs.AGAgyCLIPath
	apiURL := strings.TrimSpace(s.agPluginAPIURL)
	dirOverride := strings.TrimSpace(s.agPluginDirOverride)
	showPeak := s.prefs.AGShowCollapsedPeakCost()
	enforceGitHub := apiURL == ""
	if apiURL == "" {
		apiURL = core.AGPluginAPIURL
	}
	parentCtx := s.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	s.agPluginStatus = AGPluginChecking
	s.agPluginMessage = ""
	s.mu.Unlock()
	s.notify()

	ctx, cancel := context.WithTimeout(parentCtx, 3*time.Minute)
	defer cancel()

	setErr := func(cn, en string, err error) {
		msg := fmt.Sprintf("%s: %v", en, err)
		if zh {
			msg = fmt.Sprintf("%s：%v", cn, err)
		}
		s.mu.Lock()
		s.agPluginStatus = AGPluginError
		s.agPluginMessage = msg
		s.mu.Unlock()
		s.notify()
	}

	client := core.BuildHTTPClient(proxyURL, "tcp4", 3*time.Minute)
	if enforceGitHub {
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			return core.ValidateTrustedGitHubURL(req.URL.String())
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		setErr("请求失败", "Request failed", err)
		return
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "cc-usage-monitor/"+core.AppVersion)
	resp, err := client.Do(req)
	if err != nil {
		setErr("获取插件最新版本失败", "Failed to fetch latest plugin release", err)
		return
	}
	relBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	_ = resp.Body.Close()
	if readErr != nil || resp.StatusCode != http.StatusOK {
		if readErr == nil {
			readErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		setErr("读取插件 Release 信息失败", "Failed to read plugin release info", readErr)
		return
	}

	rel, err := core.ParseAGPluginRelease(relBody)
	if err != nil {
		setErr("解析插件版本失败", "Failed to parse plugin release", err)
		return
	}
	if enforceGitHub {
		if err := core.ValidateTrustedGitHubURL(rel.AssetURL); err != nil {
			setErr("插件下载链接未通过可信域名校验", "Untrusted plugin URL", err)
			return
		}
		if strings.TrimSpace(rel.ChecksumsURL) == "" {
			setErr("缺少 SHA256SUMS.txt 校验文件", "Missing SHA256SUMS.txt", errors.New("checksums asset absent"))
			return
		}
		if err := core.ValidateTrustedGitHubURL(rel.ChecksumsURL); err != nil {
			setErr("校验文件链接未通过可信域名校验", "Untrusted checksums URL", err)
			return
		}
	}

	s.mu.Lock()
	s.agPluginLatestVer = rel.Version
	s.agPluginStatus = AGPluginDownloading
	s.mu.Unlock()
	s.notify()

	if err := ensureNoSymlinkChain(filepath.Dir(installDir), installDir); err != nil {
		setErr("插件目录存在符号链接，已中止", "Symlink detected in plugin path", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(installDir), 0o755); err != nil {
		setErr("创建插件父目录失败", "Create plugins directory failed", err)
		return
	}

	tmpDir, err := os.MkdirTemp("", "ccmonitor-ag-plugin-*")
	if err != nil {
		setErr("创建临时目录失败", "Create temp dir failed", err)
		return
	}
	defer os.RemoveAll(tmpDir)

	zipPath := filepath.Join(tmpDir, rel.AssetName)
	gotHash, err := downloadFileWithSHA256(ctx, client, rel.AssetURL, zipPath)
	if err != nil {
		setErr("下载插件包失败", "Download plugin zip failed", err)
		return
	}

	s.mu.Lock()
	s.agPluginStatus = AGPluginVerifying
	s.mu.Unlock()
	s.notify()

	if strings.TrimSpace(rel.ChecksumsURL) != "" {
		sumReq, err := http.NewRequestWithContext(ctx, http.MethodGet, rel.ChecksumsURL, nil)
		if err != nil {
			setErr("校验请求失败", "Checksum request failed", err)
			return
		}
		sumReq.Header.Set("User-Agent", "cc-usage-monitor/"+core.AppVersion)
		sumResp, err := client.Do(sumReq)
		if err != nil {
			setErr("下载 SHA256SUMS 失败", "Download SHA256SUMS failed", err)
			return
		}
		sumBytes, sErr := io.ReadAll(io.LimitReader(sumResp.Body, 1<<20))
		_ = sumResp.Body.Close()
		if sErr != nil || sumResp.StatusCode != http.StatusOK {
			if sErr == nil {
				sErr = fmt.Errorf("HTTP %d", sumResp.StatusCode)
			}
			setErr("读取 SHA256SUMS 失败", "Read SHA256SUMS failed", sErr)
			return
		}
		wantHash, ok := core.ParseSHA256Sums(string(sumBytes), rel.AssetName)
		if !ok {
			setErr("校验清单缺少插件包条目", "Checksum entry missing", fmt.Errorf("%s", rel.AssetName))
			return
		}
		if !strings.EqualFold(gotHash, wantHash) {
			setErr("插件 SHA256 校验失败", "SHA256 mismatch", fmt.Errorf("got %s want %s", gotHash, wantHash))
			return
		}
	}

	s.mu.Lock()
	s.agPluginStatus = AGPluginInstalling
	s.mu.Unlock()
	s.notify()

	// Stage inside the same parent directory as installDir so os.Rename is atomic on the same NTFS volume.
	parentDir := filepath.Dir(installDir)
	stageDir, err := os.MkdirTemp(parentDir, ".ag-plugin-stage-*")
	if err != nil {
		setErr("创建暂存目录失败", "Create staging dir failed", err)
		return
	}
	cleanupStage := true
	defer func() {
		if cleanupStage {
			_ = os.RemoveAll(stageDir)
		}
	}()

	if err := extractPluginZipSafe(zipPath, stageDir); err != nil {
		setErr("解压插件失败", "Extract plugin failed", err)
		return
	}
	if _, ok := core.ReadInstalledAGPlugin(stageDir); !ok {
		setErr("插件包缺少必要文件（plugin.json / dist/server.mjs）", "Incomplete plugin package", errors.New("validation failed"))
		return
	}

	nodePath, nodeVer, nodeMaj, nodeOK := core.LocateNodeBinary()
	if nodeOK && nodeMaj >= 20 && nodePath != "" {
		_ = core.RewriteAGPluginMCPNodeCommand(stageDir, nodePath)
	}

	_, wasInstalled := core.ReadInstalledAGPlugin(installDir)

	backupDir := ""
	if _, err := os.Lstat(installDir); err == nil {
		backupDir = filepath.Join(parentDir, fmt.Sprintf(".ag-plugin-bak-%d", time.Now().UnixNano()))
		if err := os.Rename(installDir, backupDir); err != nil {
			setErr("备份旧版插件目录失败", "Backup old plugin dir failed", err)
			return
		}
	}

	if err := os.Rename(stageDir, installDir); err != nil {
		if backupDir != "" {
			_ = os.Rename(backupDir, installDir)
		}
		setErr("替换插件目录失败", "Replace plugin directory failed", err)
		return
	}
	cleanupStage = false
	if backupDir != "" {
		_ = os.RemoveAll(backupDir)
	}

	if dirOverride == "" {
		core.SyncAGPluginCollapsedPeakPref(platform.AGPluginDataDirs(), showPeak, time.Now())
	}

	installedVer, installedOK := core.ReadInstalledAGPlugin(installDir)
	var cfgNode string
	var cfgBroken bool
	if installedOK {
		cfgNode, cfgBroken = core.ReadAGPluginConfiguredNode(installDir)
	}

	var reloadRes core.AGPluginReloadResult
	attemptedReload := false
	if installedOK && (s.agPluginReloadHook != nil || dirOverride == "") {
		attemptedReload = true
		agyBin := platform.LocateAgyBinary(customCLI)
		if s.agPluginReloadHook != nil {
			reloadRes = s.agPluginReloadHook(agyBin, filepath.Base(installDir), wasInstalled)
		} else {
			reloadRes = core.ReloadAGPluginViaCLI(agyBin, filepath.Base(installDir), wasInstalled, time.Second)
		}
	}

	status := AGPluginDone
	var msg string
	vTag := ""
	if installedVer != "" {
		vTag = " v" + strings.TrimPrefix(installedVer, "v")
	}
	if attemptedReload {
		antigravityOpen := false
		if dirOverride == "" {
			for _, p := range platform.ListAntigravityProcesses() {
				if p.Name == "Antigravity" || p.Name == "Language Server" {
					antigravityOpen = true
					break
				}
			}
		}
		switch reloadRes.Kind {
		case core.AGPluginReloaded:
			if antigravityOpen {
				if zh {
					msg = fmt.Sprintf("插件已更新至%s 并自动热重载（若侧边栏正开着旧面板，关掉重开即可刷新界面）。", vTag)
				} else {
					msg = fmt.Sprintf("Plugin updated to%s and hot-reloaded (reopen the panel if an older view is still open).", vTag)
				}
			} else {
				if zh {
					msg = fmt.Sprintf("插件已更新至%s 并完成重载。", vTag)
				} else {
					msg = fmt.Sprintf("Plugin updated to%s and reloaded.", vTag)
				}
			}
		case core.AGPluginEnabled:
			if wasInstalled {
				if zh {
					msg = fmt.Sprintf("插件已更新至%s 并已启用。", vTag)
				} else {
					msg = fmt.Sprintf("Plugin updated to%s and enabled.", vTag)
				}
			} else {
				if zh {
					msg = fmt.Sprintf("插件%s 已安装并自动启用。", vTag)
				} else {
					msg = fmt.Sprintf("Plugin%s installed and enabled.", vTag)
				}
			}
		case core.AGPluginSkippedDisabled:
			if zh {
				msg = fmt.Sprintf("插件文件已更新至%s（当前在 Antigravity 中处于停用状态，已保留停用设置）。", vTag)
			} else {
				msg = fmt.Sprintf("Plugin files updated to%s (kept disabled to preserve your Antigravity setting).", vTag)
			}
		case core.AGPluginDisabledPendingReenable:
			status = AGPluginError
			if zh {
				msg = fmt.Sprintf("插件文件已更新至%s，但自动重新启用失败（%s）。请在 Antigravity 中手动重新启用，或执行 agy plugin enable antigravity-usage-monitor。", vTag, reloadRes.Detail)
			} else {
				msg = fmt.Sprintf("Plugin files updated to%s, but automatic re-enable failed (%s). Re-enable it in Antigravity or run agy plugin enable antigravity-usage-monitor.", vTag, reloadRes.Detail)
			}
		default:
			if zh {
				msg = fmt.Sprintf("已安装%s。在 Antigravity 窗口内无需重启即可加载（若未显示侧边栏图标请按 Ctrl+R 重载窗口）。", vTag)
			} else {
				msg = fmt.Sprintf("Installed%s. Antigravity loads it automatically (press Ctrl+R / View > Reload if the icon does not appear).", vTag)
			}
		}
	} else {
		if zh {
			msg = fmt.Sprintf("已安装 v%s。在 Antigravity 窗口内无需重启即可加载（若未显示侧边栏图标请按 Ctrl+R 重载窗口）。", installedVer)
		} else {
			msg = fmt.Sprintf("Installed v%s. Antigravity loads it automatically (press Ctrl+R / View > Reload if the icon does not appear).", installedVer)
		}
	}

	s.mu.Lock()
	s.agPluginInstalled = installedOK
	s.agPluginInstalledVer = installedVer
	s.agPluginNodeOK = nodeOK
	s.agPluginNodeVer = nodeVer
	s.agPluginNodeMajor = nodeMaj
	s.agPluginNodePath = nodePath
	s.agPluginConfiguredNode = cfgNode
	s.agPluginConfiguredBroken = cfgBroken
	s.agPluginStatus = status
	s.agPluginMessage = msg
	s.mu.Unlock()
	s.notify()
}

func (s *Store) runUninstallAGPlugin() {
	s.mu.Lock()
	switch s.agPluginStatus {
	case AGPluginChecking, AGPluginDownloading, AGPluginVerifying, AGPluginInstalling, AGPluginUninstalling:
		s.mu.Unlock()
		return
	}
	zh := s.prefs.IsChinese()
	installDir := s.agPluginDirLocked()
	var dataDirs []string
	if strings.TrimSpace(s.agPluginDirOverride) == "" {
		dataDirs = platform.AGPluginDataDirs()
	}
	s.agPluginStatus = AGPluginUninstalling
	s.agPluginMessage = ""
	s.mu.Unlock()
	s.notify()

	if err := ensureNoSymlinkChain(filepath.Dir(installDir), installDir); err != nil {
		s.mu.Lock()
		s.agPluginStatus = AGPluginError
		if zh {
			s.agPluginMessage = fmt.Sprintf("卸载中止（目录包含符号链接）：%v", err)
		} else {
			s.agPluginMessage = fmt.Sprintf("Uninstall aborted (symlink detected): %v", err)
		}
		s.mu.Unlock()
		s.notify()
		return
	}

	if err := os.RemoveAll(installDir); err != nil {
		s.mu.Lock()
		s.agPluginStatus = AGPluginError
		if zh {
			s.agPluginMessage = fmt.Sprintf("删除插件目录失败：%v", err)
		} else {
			s.agPluginMessage = fmt.Sprintf("Remove plugin directory failed: %v", err)
		}
		s.mu.Unlock()
		s.notify()
		return
	}
	for _, d := range dataDirs {
		if info, err := os.Lstat(d); err == nil && info.Mode()&os.ModeSymlink == 0 {
			_ = os.RemoveAll(d)
		}
	}

	s.mu.Lock()
	s.agPluginInstalled = false
	s.agPluginInstalledVer = ""
	s.agPluginConfiguredNode = ""
	s.agPluginConfiguredBroken = false
	s.agPluginStatus = AGPluginDone
	if zh {
		s.agPluginMessage = "已彻底卸载插件及缓存数据；若 Antigravity 正在运行，可按 Ctrl+R 重载窗口清除图标缓存。"
	} else {
		s.agPluginMessage = "Plugin and its cache were removed. Press Ctrl+R (View > Reload) in Antigravity if the icon lingers."
	}
	s.mu.Unlock()
	s.notify()
}

func ensureNoSymlinkChain(paths ...string) error {
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if info, err := os.Lstat(p); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink at %s", p)
		}
	}
	return nil
}

func downloadFileWithSHA256(ctx context.Context, client *http.Client, urlStr, destPath string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "cc-usage-monitor/"+core.AppVersion)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return "", err
	}
	defer out.Close()

	hasher := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, hasher), io.LimitReader(resp.Body, 50<<20)); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func extractPluginZipSafe(zipPath, destDir string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()

	// Detect optional single wrapping directory (e.g. `antigravity-usage-monitor/plugin.json`).
	stripPrefix := ""
	hasRootManifest := false
	topDirs := map[string]bool{}
	for _, f := range zr.File {
		clean := filepath.ToSlash(strings.TrimSpace(f.Name))
		clean = strings.TrimPrefix(clean, "./")
		if clean == "plugin.json" {
			hasRootManifest = true
			break
		}
		if idx := strings.IndexByte(clean, '/'); idx > 0 {
			topDirs[clean[:idx+1]] = true
		}
	}
	if !hasRootManifest && len(topDirs) == 1 {
		for k := range topDirs {
			stripPrefix = k
		}
	}

	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return err
	}
	for _, f := range zr.File {
		if f.Mode()&os.ModeSymlink != 0 {
			continue
		}
		relSlash := filepath.ToSlash(strings.TrimSpace(f.Name))
		relSlash = strings.TrimPrefix(relSlash, "./")
		if stripPrefix != "" {
			relSlash = strings.TrimPrefix(relSlash, stripPrefix)
		}
		if relSlash == "" || strings.HasSuffix(relSlash, "/") {
			if relSlash != "" {
				sub := filepath.Join(absDest, filepath.FromSlash(relSlash))
				if isSubPath(absDest, sub) {
					_ = os.MkdirAll(sub, 0o755)
				}
			}
			continue
		}
		relLocal := filepath.FromSlash(relSlash)
		if filepath.IsAbs(relLocal) || strings.HasPrefix(relSlash, "..") || strings.Contains(relSlash, "/../") {
			return fmt.Errorf("unsafe zip entry path %q", f.Name)
		}
		target := filepath.Join(absDest, relLocal)
		if !isSubPath(absDest, target) {
			return fmt.Errorf("zip path escapes dest: %q", f.Name)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			rc.Close()
			return err
		}
		_, copyErr := io.Copy(out, io.LimitReader(rc, 50<<20))
		closeErr := out.Close()
		rc.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}

func isSubPath(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
