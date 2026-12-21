package appui

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"ccmonitor/internal/core"
	"ccmonitor/internal/platform"
	"ccmonitor/internal/service"
)

func agRoutingSummaryTooltip(r *core.AGDashboardRoutingSummary, zh bool) string {
	if r == nil || r.Status == core.AGRoutingOK {
		return ""
	}
	lines := []string{tr(zh, "近 24 小时模型状态", "Model status (24h)")}
	if r.HardCount > 0 {
		lines = append(lines, tr(zh,
			fmt.Sprintf("模型异常: %d 次", r.HardCount),
			fmt.Sprintf("Model issues: %d", r.HardCount)))
	}
	if r.SuspectedCount > 0 {
		lines = append(lines, tr(zh,
			fmt.Sprintf("疑似降级: %d 次", r.SuspectedCount),
			fmt.Sprintf("Suspected: %d", r.SuspectedCount)))
	}
	if r.LatestAnomaly != nil {
		title := strings.TrimSpace(r.LatestAnomaly.SummaryEn)
		detail := strings.TrimSpace(r.LatestAnomaly.DetailEn)
		if zh {
			title = strings.TrimSpace(r.LatestAnomaly.SummaryZh)
			detail = strings.TrimSpace(r.LatestAnomaly.DetailZh)
		}
		sessTitle := strings.TrimSpace(r.LatestSessionTitle)
		if sessTitle == "" && r.LatestSessionID != "" {
			if len(r.LatestSessionID) > 8 {
				sessTitle = r.LatestSessionID[:8]
			} else {
				sessTitle = r.LatestSessionID
			}
		}
		if sessTitle == "" {
			sessTitle = tr(zh, "最近异常", "Latest")
		} else if tr := []rune(sessTitle); len(tr) > 24 {
			sessTitle = string(tr[:23]) + "…"
		}
		lines = append(lines, fmt.Sprintf("%s · #%d", sessTitle, r.LatestAnomaly.TurnIndex))
		if title != "" {
			lines = append(lines, title)
		}
		if detail != "" {
			lines = append(lines, detail)
		}
	}
	lines = append(lines, tr(zh, "点击标为已读并收起", "Click to mark as read and hide"))
	return strings.Join(lines, "\n")
}

func (m *PopoverModel) renderAGHeader(c *ui.Context, st service.ViewState, now time.Time, zh bool) {
	off := st.AG.OfficialReport
	local := st.AG.LocalReport
	ui.Row(c).FillWidth().Height(24).Margin(0, 0, 10, 0).Gap(8).AlignItems(ui.Center).Children(func() {
		m.renderProviderTrigger(c, st, now, zh)
		ui.Spacer(c)

		unread := core.UnreadAGDashboardRoutingSummary(local.RecentRoutingAnomalies, st.AG.RoutingReadEventKeys, now.UnixMilli())
		if rs := &unread.Summary; rs.Status != core.AGRoutingOK {
			isHard := rs.Status == core.AGRoutingHard
			tint := ColorWarning
			cnt := rs.SuspectedCount
			lbl := tr(zh, "疑似降级", "Suspected")
			if isHard {
				tint = ColorCritical
				cnt = rs.HardCount
				lbl = tr(zh, "模型异常", "Model issue")
			}
			if cnt > 1 {
				lbl = fmt.Sprintf("%s %d", lbl, cnt)
			}
			pill := ui.Row(c.Key("ag-hdr-routing")).Height(16).Padding(0, 6).Radius(8).Gap(4).Center().
				Background(tint.Alpha(0.14)).Border(0.75, tint.Alpha(0.32)).
				Cursor(ui.CursorPointer).
				Tooltip(agRoutingSummaryTooltip(rs, zh))
			if pill.Hovered() {
				pill.Background(tint.Alpha(0.22)).Border(0.75, tint.Alpha(0.50))
			}
			if pill.Clicked() {
				m.Store.MarkAGRoutingEventsRead(unread.UnreadEventKeys)
			}
			pill.Children(func() {
				ui.Box(c).Size(5.5, 5.5).Radius(2.75).Background(tint)
				ui.Text(c, lbl).FontSize(10.5).FontWeight(600).TextColor(tint).FontFeatures("tnum").SingleLine()
			})
		}

		if off.PlanTier != "" {
			badgeRow := ui.Row(c).Gap(7).AlignItems(ui.Center)
			badgeRow.Children(func() {
				AGPlanTag(c, off.PlanTier)
				if st.Prefs.AGBillingAnchorDay > 0 && local.MonthPeriod != nil && local.MonthPeriod.RemainingDays <= 5 {
					days := local.MonthPeriod.RemainingDays
					col := ColorSecondary
					if days <= 3 {
						col = ColorWarning
					}
					ui.Text(c, tr(zh, fmt.Sprintf("还剩 %d 天", days), fmt.Sprintf("%dd left", days))).
						FontSize(11).TextColor(col).FontFeatures("tnum").SingleLine()
				}
			})
			if tip := agPlanTooltip(st, zh); tip != "" {
				badgeRow.Tooltip(tip)
			}
		}
	})
}

func agPlanTooltip(st service.ViewState, zh bool) string {
	var parts []string
	off := st.AG.OfficialReport
	if off.PlanTier != "" {
		parts = append(parts, tr(zh, "订阅方案: ", "Plan: ")+off.PlanTier)
	}
	activeEmail := strings.TrimSpace(st.AG.ActiveEmail)
	if activeEmail == "" {
		activeEmail = strings.TrimSpace(off.Email)
	}
	if activeEmail != "" {
		parts = append(parts, tr(zh, "账号: ", "Account: ")+activeEmail)
	}
	if st.Prefs.AGBillingAnchorDay > 0 && st.AG.LocalReport.MonthPeriod != nil {
		parts = append(parts, tr(zh, fmt.Sprintf("账单日: 每月 %d 日", st.Prefs.AGBillingAnchorDay), fmt.Sprintf("Billing day: Day %d", st.Prefs.AGBillingAnchorDay)))
		parts = append(parts, tr(zh, fmt.Sprintf("本周期剩余: %d 天", st.AG.LocalReport.MonthPeriod.RemainingDays), fmt.Sprintf("Period left: %d days", st.AG.LocalReport.MonthPeriod.RemainingDays)))
	}
	return strings.Join(parts, "\n")
}

func (m *PopoverModel) renderAGBody(c *ui.Context, st service.ViewState, now time.Time, zh bool) {
	if st.Prefs.AGProcessesDisplay != core.DisplayHidden {
		m.renderAGProcesses(c, st, zh)
	}
	Hairline(c)

	showLimits := st.Prefs.LimitsDisplay != core.DisplayHidden
	showSpeed := st.Prefs.AGShowEstimatedSpeed && st.Prefs.SpeedDisplay != core.DisplayHidden
	showSpend := st.Prefs.SpendDisplay != core.DisplayHidden

	if !showLimits && !showSpeed && !showSpend {
		ui.Box(c).FillWidth().Padding(16, 0).Children(func() {
			EmptyNote(c, IconSliders, tr(zh, "面板里的内容都已隐藏", "Everything in the panel is hidden"),
				tr(zh, "可以在「设置 › 面板」中选择要显示的内容", "Choose what to show in Settings > Panel."), nil)
		})
		return
	}

	sectionCount := 0
	sep := func() {
		if sectionCount > 0 {
			Hairline(c)
		}
		sectionCount++
	}

	if showLimits {
		sep()
		m.renderAGLimitsSection(c, st, now, zh)
	}
	if showSpeed {
		sep()
		m.renderAGSpeedSection(c, st, now, zh)
	}
	if showSpend {
		sep()
		m.renderAGSpendSection(c, st, now, zh)
	}
}

func formatAGAgentRelativeAge(ref time.Time, now time.Time, zh bool) (string, bool) {
	age := now.Sub(ref)
	if age < 0 {
		age = 0
	}
	isLongSilent := age >= 20*time.Minute
	if age < time.Minute {
		return tr(zh, "刚刚", "now"), isLongSilent
	}
	return core.FormatRelative(ref, now, zh), isLongSilent
}

func agRunningAgentsTooltip(
	agents []core.AGRunningAgentInfo,
	activities map[string]core.AGSessionActivitySnapshot,
	sessionEvents map[string][]core.AGRoutingEvent,
	readEventKeys map[string]bool,
	money core.MoneyFormat,
	now time.Time,
	zh bool,
) string {
	if len(agents) == 0 {
		return ""
	}
	cutoff24h := now.Add(-24 * time.Hour).UnixMilli()
	lines := []string{tr(zh, fmt.Sprintf("运行中的 Agent（%d）", len(agents)), fmt.Sprintf("Running Agents (%d)", len(agents)))}
	limit := min(8, len(agents))
	for i := 0; i < limit; i++ {
		a := agents[i]
		act, hasAct := activities[a.ID]

		title := strings.TrimSpace(a.Title)
		if title == "" {
			title = a.ID
		}
		if r := []rune(title); len(r) > 28 {
			title = string(r[:27]) + "…"
		}

		var refTime *time.Time
		if hasAct && act.LastResponseAt != nil {
			refTime = act.LastResponseAt
		} else if a.LastModifiedAt != nil {
			refTime = a.LastModifiedAt
		}
		ageTxt := ""
		longSilent := false
		if refTime != nil {
			ageTxt, longSilent = formatAGAgentRelativeAge(*refTime, now, zh)
		}

		var rightVal string
		if a.SubagentCount > 0 {
			subLbl := tr(zh, fmt.Sprintf("+%d 子任务", a.SubagentCount), fmt.Sprintf("+%d sub", a.SubagentCount))
			if ageTxt != "" {
				rightVal = subLbl + " · " + ageTxt
			} else {
				rightVal = subLbl
			}
		} else if ageTxt != "" {
			rightVal = ageTxt
		} else {
			rightVal = tr(zh, "运行中", "Running")
		}
		if longSilent {
			rightVal += tr(zh, "（静止 >20m）", " (>20m idle)")
		}
		lines = append(lines, title+" · "+rightVal)

		if a.Source == core.AGAgentExternal && strings.TrimSpace(a.SourceLabel) != "" {
			lines = append(lines, "  "+tr(zh, "来源：", "Source: ")+a.SourceLabel)
		}
		if !hasAct {
			continue
		}

		var line1Parts []string
		if act.LatestModelDisplay != "" {
			line1Parts = append(line1Parts, act.LatestModelDisplay)
		}
		if act.TodayRequestCount > 0 {
			turns := tr(zh, fmt.Sprintf("%d 轮", act.TodayRequestCount), fmt.Sprintf("%d turns", act.TodayRequestCount))
			if act.TodayCostUSD > 0 {
				line1Parts = append(line1Parts, money.Format(act.TodayCostUSD)+" · "+turns)
			} else {
				line1Parts = append(line1Parts, turns)
			}
		}
		if act.LatestContextTokens > 0 {
			line1Parts = append(line1Parts, tr(zh, "上下文 ", "Ctx ")+core.FormatMagnitude(act.LatestContextTokens, zh))
		}
		if len(line1Parts) > 0 {
			lines = append(lines, "  "+strings.Join(line1Parts, " · "))
		}

		var line2Parts []string
		if act.LatestToolName != "" {
			line2Parts = append(line2Parts, act.LatestToolName)
		}
		if act.HasRecentToolCounts() {
			var counts []string
			if act.Recent1hEditCount > 0 {
				counts = append(counts, tr(zh, fmt.Sprintf("编辑 %d", act.Recent1hEditCount), fmt.Sprintf("edit %d", act.Recent1hEditCount)))
			}
			if act.Recent1hCommandCount > 0 {
				counts = append(counts, tr(zh, fmt.Sprintf("命令 %d", act.Recent1hCommandCount), fmt.Sprintf("cmd %d", act.Recent1hCommandCount)))
			}
			if act.Recent1hReadCount > 0 {
				counts = append(counts, tr(zh, fmt.Sprintf("读 %d", act.Recent1hReadCount), fmt.Sprintf("read %d", act.Recent1hReadCount)))
			}
			line2Parts = append(line2Parts, strings.Join(counts, " · "))
		}
		if len(line2Parts) > 0 {
			lines = append(lines, "  "+strings.Join(line2Parts, " · "))
		}

		if act.ChildSummary != nil && act.ChildSummary.HasModelDrift {
			modeNm := act.ChildSummary.Mode.DisplayName(zh)
			if zh {
				lines = append(lines, fmt.Sprintf("  ↳ %s ×%d（模型不一致：%s）", modeNm, act.ChildSummary.ChildCount, act.ChildSummary.ChildPrimaryModelDisplayName))
			} else {
				lines = append(lines, fmt.Sprintf("  ↳ %s ×%d (drift: %s)", modeNm, act.ChildSummary.ChildCount, act.ChildSummary.ChildPrimaryModelDisplayName))
			}
		}

		unreadHealth := core.UnreadAGSessionRoutingHealth(a.ID, sessionEvents[a.ID], readEventKeys, &cutoff24h, "")
		if unreadHealth != nil && unreadHealth.Status != core.AGRoutingOK {
			isHard := unreadHealth.Status == core.AGRoutingHard
			if unreadHealth.LatestAnomaly != nil {
				sum := unreadHealth.LatestAnomaly.SummaryEn
				if zh {
					sum = unreadHealth.LatestAnomaly.SummaryZh
				}
				if isHard {
					lines = append(lines, "  "+tr(zh, "模型异常：", "Model issue: ")+sum)
				} else {
					lines = append(lines, "  "+tr(zh, "疑似降级：", "Suspected downgrade: ")+sum)
				}
			} else if isHard {
				lines = append(lines, "  "+tr(zh, "检测到模型异常", "Model issue detected"))
			} else {
				lines = append(lines, "  "+tr(zh, "检测到疑似降级", "Suspected downgrade detected"))
			}
		}
	}
	if len(agents) > 8 {
		extra := len(agents) - 8
		lines = append(lines, tr(zh, fmt.Sprintf("另有 %d 个运行中会话", extra), fmt.Sprintf("+%d more running", extra)))
	}
	return strings.Join(lines, "\n")
}

func agAgentsForProcessTask(t platform.ClaudeTask, st service.ViewState) []core.AGRunningAgentInfo {
	running := st.AG.RunningAgents
	switch t.Name {
	case "Antigravity":
		return running.DesktopAgents
	case "agy CLI":
		if strings.TrimSpace(t.IsolatedDataRoot) == "" {
			return running.CLIAgents
		}
		var matchedID string
		for _, ext := range st.AG.ExternalSources {
			if ext.Status == core.AGExtStatusEnabled && core.AGPathsEqual(ext.RootPath, t.IsolatedDataRoot) {
				matchedID = ext.ID
				break
			}
		}
		if matchedID == "" {
			return nil
		}
		var matched []core.AGRunningAgentInfo
		for _, a := range running.ExternalAgents {
			if a.SourceID == matchedID {
				matched = append(matched, a)
			}
		}
		return matched
	default:
		return nil
	}
}

func (m *PopoverModel) renderAGProcesses(c *ui.Context, st service.ViewState, zh bool) {
	procs := st.AG.Processes
	running := st.AG.RunningAgents
	money := core.NewMoneyFormatWithRates(st.Prefs.Currency, st.FXRates)
	now := time.Now()
	expanded := m.agProcExpanded || st.Prefs.AGProcessesDisplay == core.DisplayDetailed
	ui.Column(c).FillWidth().Margin(0, 0, 8, 0).Gap(4).Children(func() {
		SectionHeader(c, "ag-sec-proc", tr(zh, "活跃进程", "Processes"), !expanded, func() {
			m.agProcExpanded = !m.agProcExpanded
		}, func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				if running.TotalCount() > 0 {
					runLbl := fmt.Sprintf("%d running", running.TotalCount())
					if zh {
						runLbl = fmt.Sprintf("%d 运行中", running.TotalCount())
					}
					badge := ui.Row(c.Key("ag-run-hdr")).Gap(4).AlignItems(ui.Center).
						Tooltip(agRunningAgentsTooltip(running.AllAgents(), st.AG.SessionActivities, st.AG.LocalReport.SessionRoutingEvents, st.AG.RoutingReadEventKeys, money, now, zh))
					badge.Children(func() {
						ui.Box(c).Size(5, 5).Radius(2.5).Background(ColorAGAccent)
						ui.Text(c, runLbl).FontSize(10.5).FontWeight(500).TextColor(ColorAGAccent).FontFeatures("tnum").SingleLine()
					})
				}
				ui.Text(c, fmt.Sprintf("%d", len(procs))).FontSize(10.5).TextColor(ColorSecondary).FontFeatures("tnum").SingleLine()
			})
		})
		if expanded {
			if len(procs) == 0 {
				ui.Text(c, tr(zh, "当前无运行中的 agy / Antigravity 进程", "No running agy / Antigravity processes")).
					FontSize(10.5).TextColor(ColorTertiary)
				return
			}
			ui.Column(c).FillWidth().Gap(2).Children(func() {
				for _, task := range procs {
					t := task
					row := ui.Row(c.Key(fmt.Sprintf("ag-proc-%d-%s", t.PID, t.Name))).FillWidth().Height(24).Padding(0, 4).Gap(7).Radius(6).AlignItems(ui.Center)
					rowAgents := agAgentsForProcessTask(t, st)
					if len(rowAgents) > 0 {
						row.Tooltip(agRunningAgentsTooltip(rowAgents, st.AG.SessionActivities, st.AG.LocalReport.SessionRoutingEvents, st.AG.RoutingReadEventKeys, money, now, zh))
					}
					hov := row.Hovered()
					if hov {
						row.Background(ColorHover)
					}
					row.Children(func() {
						ui.Box(c).Size(5, 5).Radius(2.5).Background(ColorLive)
						ui.Text(c, t.Name).FontSize(11.5).FontWeight(500).TextColor(ColorText).SingleLine()
						if t.IsolatedSourceLabel != "" {
							Chip(c, t.IsolatedSourceLabel, ColorAGAccent)
						} else if t.CallerLabel != "" {
							Chip(c, t.CallerLabel, ColorSecondary)
						}
						if len(rowAgents) > 0 {
							rl := fmt.Sprintf("%d running", len(rowAgents))
							if zh {
								rl = fmt.Sprintf("%d 运行中", len(rowAgents))
							}
							ui.Row(c).Gap(3).AlignItems(ui.Center).Children(func() {
								ui.Box(c).Size(4.5, 4.5).Radius(2.25).Background(ColorAGAccent)
								ui.Text(c, rl).FontSize(10).FontWeight(500).TextColor(ColorAGAccent).FontFeatures("tnum").SingleLine()
							})
						}
						if t.Detached {
							Chip(c, tr(zh, "无终端", "Detached"), ColorWarning)
						}
						if t.Detail != "" {
							ui.Text(c, t.Detail).FontSize(10.5).TextColor(ColorTertiary).SingleLine().Grow(1)
						} else {
							ui.Spacer(c)
						}
						if hov {
							fq := ui.Row(c.Key("ag-fq")).Height(18).Padding(0, 8).Radius(9).Center().
								Background(ColorCritical.Alpha(0.16)).Cursor(ui.CursorPointer)
							if fq.Clicked() {
								m.Store.ForceQuitAntigravityProcess(t)
							}
							fq.Children(func() {
								ui.Text(c, tr(zh, "强制退出", "Force quit")).FontSize(10.5).FontWeight(600).TextColor(ColorCritical).SingleLine()
							})
						} else if t.Bytes > 0 {
							ui.Text(c, platform.FormatBytes(t.Bytes)).FontSize(10.5).TextColor(ColorTertiary).FontFeatures("tnum").SingleLine()
						}
					})
				}
			})
		}
	})
}

func (m *PopoverModel) renderAGLimitsSection(c *ui.Context, st service.ViewState, now time.Time, zh bool) {
	if m.agHoveredBucket == nil {
		m.agHoveredBucket = map[string]bool{}
	}
	off := st.AG.OfficialReport
	collapsed := st.Prefs.AGCollapsedLimits

	ui.Column(c).FillWidth().Padding(11, 0).Gap(10).Children(func() {
		SectionHeader(c, "ag-sec-limits", tr(zh, "用量限额", "Limits"), collapsed, func() {
			m.Store.UpdatePrefs(func(p *core.Preferences) { p.AGCollapsedLimits = !p.AGCollapsedLimits })
		}, func() {
			if collapsed && len(off.Buckets) > 0 {
				ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
					lim := min(2, len(off.Buckets))
					for i := 0; i < lim; i++ {
						b := off.Buckets[i]
						ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
							ui.Text(c, core.AGBucketShortName(b.BucketID, b.WindowKind, zh)).FontSize(10.5).TextColor(ColorTertiary).SingleLine()
							ui.Text(c, fmt.Sprintf("%d%%", b.UsedPercentInt())).FontSize(10.5).FontWeight(500).
								TextColor(AGLevelColor(b.UsedFraction, b.IsOverPace())).FontFeatures("tnum").SingleLine()
						})
					}
				})
				return
			}
			if st.AG.IsSyncing {
				ui.Text(c, tr(zh, "正在同步…", "Syncing…")).FontSize(10.5).TextColor(ColorAGAccent).SingleLine()
			} else if off.HasSnapshot() && off.SnapshotCapturedAt != nil {
				rel := core.FormatRelative(*off.SnapshotCapturedAt, now, zh)
				lbl := tr(zh, rel+"同步", "Synced "+rel)
				col := ColorTertiary
				if off.IsStale {
					lbl += tr(zh, " · 建议刷新", " · Stale")
					col = ColorWarning
				}
				ui.Text(c, lbl).FontSize(10.5).TextColor(col).FontFeatures("tnum").SingleLine()
			}
		})

		if collapsed {
			return
		}

		needsLogin := st.AG.AuthRequired || off.AgentState == "authenticating" || (off.HasSnapshot() && len(off.Buckets) > 0 && strings.TrimSpace(off.Email) == "")

		if !off.HasSnapshot() || len(off.Buckets) == 0 {
			activeEmail := strings.TrimSpace(st.AG.ActiveEmail)
			if activeEmail == "" {
				activeEmail = strings.TrimSpace(off.Email)
			}
			mismatchEmail := strings.TrimSpace(st.AG.SnapshotMismatchEmail)
			title := tr(zh, "等待同步官方额度", "Waiting for official limits")
			detail := tr(zh, "点击「立即同步」从 agy CLI 获取最新额度；若尚未登录，请先点击「终端登录 agy」。",
				"Click Sync now to fetch limits from agy CLI, or sign in first if needed.")
			if st.AG.IsSyncing {
				if mismatchEmail != "" && activeEmail != "" {
					title = tr(zh, "正在同步新账号官方额度…", "Syncing new account limits…")
					detail = tr(zh,
						fmt.Sprintf("检测到桌面端已切换为 %s（旧缓存属于 %s），正在刷新官方额度。", activeEmail, mismatchEmail),
						fmt.Sprintf("Desktop switched to %s (cached snapshot belonged to %s). Refreshing official limits.", activeEmail, mismatchEmail))
				} else {
					title = tr(zh, "正在后台同步官方额度…", "Syncing official limits in background…")
				}
			} else if st.AG.CLIBinaryPath == "" {
				title = tr(zh, "未检测到 agy CLI", "agy CLI not detected")
				detail = tr(zh, "请先安装 Antigravity CLI 或在设置中指定 agy 路径；本地日志统计可直接使用。",
					"Install Antigravity CLI or set the agy path in Settings. Local log stats work without it.")
			} else if mismatchEmail != "" {
				title = tr(zh, "检测到桌面端已切换账号，需登录 agy CLI", "Account switched — agy CLI sign-in required")
				acctDesc := tr(zh, "当前桌面端账号", "Desktop is signed in")
				if activeEmail != "" {
					acctDesc = tr(zh, fmt.Sprintf("桌面端当前已登录 %s", activeEmail), fmt.Sprintf("Desktop is signed in as %s", activeEmail))
				}
				detail = tr(zh,
					fmt.Sprintf("%s（旧额度缓存属于 %s）。本地统计已自动切到当前账号，点击「终端登录 agy」即可同步新账号官方额度。", acctDesc, mismatchEmail),
					fmt.Sprintf("%s (cached limits belonged to %s). Local stats already switched to the current account; click Sign in agy CLI to sync new limits.", acctDesc, mismatchEmail))
			} else if needsLogin {
				title = tr(zh, "需要登录 agy CLI", "agy CLI sign-in required")
				detail = tr(zh, "在终端完成一次 agy 登录后即可关闭终端，之后自动后台同步官方额度；本地日志统计可直接使用。",
					"Sign in once with agy in terminal, then close it — official limits sync automatically. Local log stats work without it.")
			} else if strings.TrimSpace(st.AG.Feedback) != "" {
				title = tr(zh, "暂未获取到官方额度", "Official limits unavailable")
				detail = st.AG.Feedback
			}
			EmptyNote(c, IconTerm, title, detail, func() {
				ui.Row(c).Gap(6).Margin(4, 0, 0, 0).Children(func() {
					FooterButton(c, "ag-btn-login", IconTerm, tr(zh, "终端登录 agy", "Sign in agy CLI"), false, func() {
						m.Store.LaunchAgyLogin()
					})
					if st.AG.CLIBinaryPath != "" {
						FooterButton(c, "ag-btn-sync", IconRefresh, tr(zh, "立即同步", "Sync now"), st.AG.IsSyncing, func() {
							go m.Store.SyncAntigravityOfficialUser()
						})
					} else if m.Actions.OpenSettings != nil {
						FooterButton(c, "ag-btn-cfg", IconSliders, tr(zh, "配置路径", "Set path"), false, m.Actions.OpenSettings)
					}
				})
			})
			return
		}

		groups := groupAGQuotaBuckets(off.Buckets, zh)
		isCompact := st.Prefs.LimitsDisplay == core.DisplayCompact
		ui.Column(c).FillWidth().Gap(10).Children(func() {
			for idx, grp := range groups {
				if idx > 0 {
					Hairline(c)
				}
				m.renderAGQuotaGroup(c, grp, isCompact, st.Prefs, zh)
			}
		})

		if needsLogin {
			EmptyNote(c, IconTerm, tr(zh, "agy CLI 登录已失效", "agy CLI sign-in required"),
				tr(zh, "登录到期或已退出，重新登录后即可关闭终端", "Session expired or signed out. Sign in once, then close terminal."), func() {
					FooterButton(c, "ag-btn-relogin", IconTerm, tr(zh, "终端登录 agy", "Sign in agy CLI"), false, func() {
						m.Store.LaunchAgyLogin()
					})
				})
		}
	})
}

type agQuotaGroup struct {
	ID        string
	Title     string
	Accent    ui.Color
	IsPrimary bool
	Buckets   []core.AGQuotaBucketEval
}

func (g agQuotaGroup) isAllUnused() bool {
	for _, b := range g.Buckets {
		if b.UsedPercentInt() != 0 || b.IsResetElapsed {
			return false
		}
	}
	return len(g.Buckets) > 0
}

func agGroupKey(bucketID string) string {
	lower := strings.ToLower(bucketID)
	switch {
	case strings.Contains(lower, "gemini"):
		return "gemini"
	case strings.Contains(lower, "3p") || strings.Contains(lower, "third"):
		return "3p"
	case strings.Contains(lower, "claude"):
		return "claude"
	case strings.Contains(lower, "gpt"):
		return "gpt"
	default:
		k := strings.ReplaceAll(lower, "-5h", "")
		k = strings.ReplaceAll(k, "-weekly", "")
		return strings.TrimSpace(k)
	}
}

func groupAGQuotaBuckets(buckets []core.AGQuotaBucketEval, zh bool) []agQuotaGroup {
	byKey := map[string][]core.AGQuotaBucketEval{}
	for _, b := range buckets {
		k := agGroupKey(b.BucketID)
		byKey[k] = append(byKey[k], b)
	}
	orderRank := func(k string) int {
		switch k {
		case "gemini":
			return 0
		case "3p":
			return 1
		default:
			return 2
		}
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		ri, rj := orderRank(keys[i]), orderRank(keys[j])
		if ri != rj {
			return ri < rj
		}
		return keys[i] < keys[j]
	})

	winRank := func(k core.AGQuotaWindowKind) int {
		switch k {
		case core.AGWindowFiveHour:
			return 0
		case core.AGWindowWeekly:
			return 1
		default:
			return 2
		}
	}

	groups := make([]agQuotaGroup, 0, len(keys))
	for _, k := range keys {
		list := byKey[k]
		sort.Slice(list, func(i, j int) bool {
			wi, wj := winRank(list[i].WindowKind), winRank(list[j].WindowKind)
			if wi != wj {
				return wi < wj
			}
			return list[i].BucketID < list[j].BucketID
		})
		var title string
		accent := ColorSecondary
		switch k {
		case "gemini":
			title = "Gemini"
			accent = ColorAGAccent
		case "3p":
			title = tr(zh, "第三方模型", "Third-Party")
			accent = ui.Hex("#C4B5FD")
		default:
			if k != "" {
				title = strings.ToUpper(k[:1]) + k[1:]
			} else {
				title = k
			}
		}
		groups = append(groups, agQuotaGroup{
			ID:        k,
			Title:     title,
			Accent:    accent,
			IsPrimary: k == "gemini",
			Buckets:   list,
		})
	}
	return groups
}

func agQuotaRowTitle(b core.AGQuotaBucketEval, zh bool) string {
	switch b.WindowKind {
	case core.AGWindowFiveHour:
		return tr(zh, "5 小时", "5-hour")
	case core.AGWindowWeekly:
		return tr(zh, "本周", "Weekly")
	default:
		return core.AGBucketDisplayName(b.BucketID, b.WindowKind, zh)
	}
}

func (m *PopoverModel) renderAGQuotaGroup(c *ui.Context, g agQuotaGroup, isCompact bool, prefs core.Preferences, zh bool) {
	canAutoCollapse := !g.IsPrimary && g.isAllUnused()
	expanded := !canAutoCollapse || m.agExpandedQuotaGroups[g.ID]

	ui.Column(c.Key("ag-grp-"+g.ID)).FillWidth().Gap(8).Children(func() {
		if canAutoCollapse {
			hdr := ui.Row(c.Key("ag-qgrp-"+g.ID)).FillWidth().Height(20).AlignItems(ui.Center).Gap(6).Cursor(ui.CursorPointer)
			if hdr.Clicked() {
				if m.agExpandedQuotaGroups == nil {
					m.agExpandedQuotaGroups = map[string]bool{}
				}
				m.agExpandedQuotaGroups[g.ID] = !m.agExpandedQuotaGroups[g.ID]
			}
			hdr.Children(func() {
				ui.Text(c, g.Title).FontSize(11).FontWeight(500).TextColor(g.Accent).SingleLine()
				if !expanded {
					ui.Text(c, tr(zh, "本周期未使用", "Not used yet")).FontSize(10.5).TextColor(ColorTertiary).SingleLine()
				}
				ui.Spacer(c)
				if !expanded {
					ui.Text(c, "0%").FontSize(10.5).FontWeight(500).TextColor(ColorTertiary).FontFeatures("tnum").SingleLine()
					ui.Icon(c, IconChevRt).FontSize(9).TextColor(ColorTertiary)
				} else {
					ui.Text(c, tr(zh, "收起", "Hide")).FontSize(10.5).TextColor(ColorTertiary).SingleLine()
					ui.Icon(c, IconChevDn).FontSize(9).TextColor(ColorTertiary)
				}
			})
		} else {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Text(c, g.Title).FontSize(11).FontWeight(500).TextColor(g.Accent).SingleLine()
				ui.Spacer(c)
			})
		}

		if !expanded {
			return
		}

		gap := float32(9)
		if isCompact {
			gap = 8
		}
		ui.Column(c).FillWidth().Gap(gap).Children(func() {
			for _, b := range g.Buckets {
				rowTitle := agQuotaRowTitle(b, zh)
				if isCompact {
					var mark *float64
					if b.SafeLineFraction != nil && !b.IsResetElapsed {
						v := *b.SafeLineFraction
						mark = &v
					}
					valCol := AGLevelColor(b.UsedFraction, b.IsOverPace())
					if b.IsResetElapsed {
						valCol = ColorAGSafeGreen
					}
					ui.Row(c.Key("ag-cl-"+b.BucketID)).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
						ui.Text(c, rowTitle).Width(52).FontSize(12).TextColor(ColorText).SingleLine()
						ui.Box(c).Grow(1).Children(func() {
							ThinBar(c, "ag-cbar-"+b.BucketID, b.UsedFraction, AGLevelColor(b.UsedFraction, false), mark, b.IsOverPace(), nil)
						})
						ui.Text(c, fmt.Sprintf("%d%%", b.UsedPercentInt())).Width(34).TextAlign(ui.End).
							FontSize(12).FontWeight(500).TextColor(valCol).FontFeatures("tnum").SingleLine()
					})
				} else {
					m.renderAGLimitRowDetailed(c, b, rowTitle, prefs, zh)
				}
			}
		})
	})
}

func (m *PopoverModel) renderAGLimitRowDetailed(c *ui.Context, b core.AGQuotaBucketEval, title string, prefs core.Preferences, zh bool) {
	valCol := AGLevelColor(b.UsedFraction, b.IsOverPace())
	if b.IsResetElapsed {
		valCol = ColorAGSafeGreen
	}
	var mark *float64
	if b.SafeLineFraction != nil && !b.IsResetElapsed {
		v := *b.SafeLineFraction
		mark = &v
	}
	pointing := m.agHoveredBucket[b.BucketID]

	ui.Column(c.Key("ag-lr-"+b.BucketID)).FillWidth().Gap(3).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Baseline).Children(func() {
			ui.Text(c, title).FontSize(12.5).TextColor(ColorText).SingleLine()
			ui.Spacer(c)
			ui.Text(c, fmt.Sprintf("%d%%", b.UsedPercentInt())).FontSize(12.5).FontWeight(500).
				TextColor(valCol).FontFeatures("tnum").SingleLine()
		})

		ThinBar(c, "ag-bar-"+b.BucketID, b.UsedFraction, AGLevelColor(b.UsedFraction, false), mark, b.IsOverPace(), &pointing)
		m.agHoveredBucket[b.BucketID] = pointing

		ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
			if safePct := b.SafeLinePercentInt(); pointing && safePct != nil && !b.IsResetElapsed {
				if b.IsPaceSettling {
					ui.Text(c, tr(zh, fmt.Sprintf("安全线 %d%% · 刚开启周期", *safePct),
						fmt.Sprintf("Safe line %d%% · Settling", *safePct))).
						FontSize(10.5).TextColor(ColorSecondary).FontFeatures("tnum").SingleLine()
				} else if b.IsOverPace() {
					ui.Text(c, tr(zh, fmt.Sprintf("安全线 %d%% · 已超速", *safePct),
						fmt.Sprintf("Safe line %d%% · Over pace", *safePct))).
						FontSize(10.5).TextColor(ColorCritical).FontFeatures("tnum").SingleLine()
				} else {
					headroomPct := max(0, *safePct-b.UsedPercentInt())
					ui.Text(c, tr(zh, fmt.Sprintf("安全线 %d%% · 安全余量 %d%%", *safePct, headroomPct),
						fmt.Sprintf("Safe line %d%% · Headroom %d%%", *safePct, headroomPct))).
						FontSize(10.5).TextColor(ColorSecondary).FontFeatures("tnum").SingleLine()
				}
			} else if b.IsResetElapsed {
				ui.Text(c, tr(zh, "已重置", "Reset")).FontSize(10.5).TextColor(ColorTertiary).SingleLine()
			} else if b.RemainingUntilReset != nil {
				rem := *b.RemainingUntilReset
				left := core.FormatCountdown(rem, zh)
				ui.Text(c, tr(zh, "重置倒计时 "+left, "Resets in "+left)).FontSize(10.5).TextColor(ColorTertiary).FontFeatures("tnum").SingleLine()
				if prefs.ShowResetCountdown {
					ui.Spacer(c)
					ui.Text(c, core.FormatClock(rem, zh)).FontSize(10.5).TextColor(ColorSecondary).FontFeatures("tnum").SingleLine()
				}
			}
		})
	})
}

func (m *PopoverModel) renderAGSpeedSection(c *ui.Context, st service.ViewState, now time.Time, zh bool) {
	speed := st.AG.LocalReport.OutputSpeed
	usedPct, usedTokens, ctxSize, hasActiveCtx := core.ResolveAGContextWindow(st.AG.OfficialReport, st.AG.LocalReport)
	hasActiveCtx = hasActiveCtx && ctxSize > 0
	collapsed := st.Prefs.AGCollapsedSpeed

	ui.Column(c).FillWidth().Padding(12, 0).Gap(8).Children(func() {
		SectionHeader(c, "ag-sec-speed", tr(zh, "输出速度", "Output speed"), collapsed, func() {
			m.Store.UpdatePrefs(func(p *core.Preferences) { p.AGCollapsedSpeed = !p.AGCollapsedSpeed })
		}, func() {
			speedPrefix := "~"
			if speed.IsExact {
				speedPrefix = ""
			}
			if collapsed {
				if tok := speed.DisplayTokPerSec(); tok != nil {
					ui.Text(c, fmt.Sprintf("%s%d tok/s", speedPrefix, int(math.Round(*tok)))).FontSize(10.5).FontWeight(500).
						TextColor(ColorSecondary).FontFeatures("tnum").SingleLine()
				} else {
					ui.Text(c, tr(zh, "最近 1 小时没有回复", "No replies in 1h")).FontSize(10.5).TextColor(ColorTertiary).SingleLine()
				}
				return
			}
			if speed.IsRecentlyActive && speed.LastResponseAgeSec != nil {
				age := int(math.Round(*speed.LastResponseAgeSec))
				ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
					ui.Box(c).Size(5, 5).Radius(2.5).Background(ColorLive)
					ui.Text(c, tr(zh, fmt.Sprintf("生成活跃 · %ds 前", age), fmt.Sprintf("Active · %ds ago", age))).
						FontSize(10.5).TextColor(ColorSecondary).FontFeatures("tnum").SingleLine()
				})
			} else if st.AG.OfficialReport.ActiveModelName != "" && hasActiveCtx {
				ui.Text(c, st.AG.OfficialReport.ActiveModelName).FontSize(10.5).TextColor(ColorTertiary).SingleLine()
			}
		})

		if collapsed {
			return
		}

		tokPtr := speed.DisplayTokPerSec()
		if tokPtr == nil {
			EmptyNote(c, IconPulse, tr(zh, "最近 1 小时没有回复", "No replies in the last hour"),
				tr(zh, "Antigravity 写完回复后，这里显示估算的每秒输出 token", "Approximate tokens per second appear here after a reply."), nil)
			return
		}

		speedPrefix := "~"
		speedTip := tr(zh, "基于本地对话间隔近似估算。点击右侧图表可切换折线图与 1 小时散点图。",
			"Estimated from local transcript intervals. Click chart to toggle sparkline / 1h dot plot.")
		if speed.IsExact {
			speedPrefix = ""
			speedTip = tr(zh, "基于 Antigravity 会话步骤时间线计算的纯解码输出速度（已扣除首字延迟，取中位数）。点击右侧图表可切换折线图与 1 小时散点图。",
				"Exact decode speed excluding TTFT (median) from Antigravity step timings. Click chart to toggle sparkline / 1h dot plot.")
		}

		recentSpark := speed.Samples
		if len(recentSpark) > 18 {
			recentSpark = recentSpark[len(recentSpark)-18:]
		}

		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
			ui.Column(c).Grow(1).Gap(2).Children(func() {
				ui.Row(c).AlignItems(ui.Baseline).Gap(3).
					Tooltip(speedTip).
					Children(func() {
						ui.Text(c, fmt.Sprintf("%s%d", speedPrefix, int(math.Round(*tokPtr)))).
							FontSize(25).FontWeight(600).LetterSpacing(-0.4).TextColor(ColorText).FontFeatures("tnum").SingleLine()
						ui.Text(c, "tok/s").FontSize(11.5).TextColor(ColorSecondary).SingleLine()
					})

				if m.agHoveredSpark >= 0 && m.agHoveredSpark < len(recentSpark) {
					hs := recentSpark[m.agHoveredSpark]
					p := "~"
					if hs.IsExact {
						p = ""
					}
					meta := fmt.Sprintf("%s · %s%d tok/s · %s",
						hs.Timestamp.Local().Format("15:04"), p, int(math.Round(hs.TokensPerSec)), core.FormatMagnitude(hs.OutputTokens, zh))
					if hs.TTFTMs > 0 {
						meta += fmt.Sprintf(" · %s %.1fs", tr(zh, "首字", "TTFT"), float64(hs.TTFTMs)/1000.0)
					}
					ui.Text(c, meta).
						FontSize(10.5).TextColor(ColorSecondary).FontFeatures("tnum").SingleLine()
				} else {
					winLbl := tr(zh, "近 1 小时", "Last 1 hr")
					if speed.Recent5mTokPerSec != nil {
						winLbl = tr(zh, "近 5 分钟", "Last 5 min")
					}
					var ttftMs *float64
					if speed.IsExact {
						if speed.AverageTTFTMs != nil && *speed.AverageTTFTMs >= 0 {
							ttftMs = speed.AverageTTFTMs
						} else if speed.MedianTTFTMs != nil && *speed.MedianTTFTMs > 0 {
							v := float64(*speed.MedianTTFTMs)
							ttftMs = &v
						}
					}
					if ttftMs != nil {
						if *ttftMs >= 1000 {
							winLbl += fmt.Sprintf(" · TTFT %.1fs", *ttftMs/1000.0)
						} else {
							winLbl += fmt.Sprintf(" · TTFT %dms", int(math.Round(*ttftMs)))
						}
					}
					if speed.LatestModelName != "" {
						winLbl += " · " + speed.LatestModelName
					}
					ui.Text(c, winLbl).FontSize(10.5).TextColor(ColorTertiary).SingleLine()
				}
			})

			if m.agShowDotChart {
				btn := ui.Column(c.Key("ag-spd-back")).AlignItems(ui.End).Gap(2).Cursor(ui.CursorPointer)
				if btn.Clicked() {
					m.agShowDotChart = false
					m.agHoveredDotID = 0
				}
				btn.Children(func() {
					if speed.Recent1hTokPerSec != nil {
						ui.Text(c, fmt.Sprintf("%s%d tok/s", speedPrefix, int(math.Round(*speed.Recent1hTokPerSec)))).
							FontSize(12).FontWeight(500).TextColor(ColorSecondary).FontFeatures("tnum").SingleLine()
					}
					ui.Text(c, tr(zh, fmt.Sprintf("近 1 小时 · %d 次", speed.Recent1hReplyCount), fmt.Sprintf("Last 1h · %d", speed.Recent1hReplyCount))).
						FontSize(10).TextColor(ColorTertiary).FontFeatures("tnum").SingleLine()
				})
			} else if len(speed.Samples) >= 2 {
				AGSparkline(c, "ag-spd-spark", speed.Samples, &m.agHoveredSpark, func() {
					m.agHoveredSpark = -1
					m.agShowDotChart = true
				})
			}
		})

		if m.agShowDotChart && len(speed.Samples) > 0 {
			ui.Column(c).FillWidth().Gap(4).Children(func() {
				AGSpeedDotChart(c, "ag-spd-dot", speed.Samples, st.AG.LocalReport.UpdatedAt, &m.agHoveredDotID, func() {
					m.agHoveredDotID = 0
					m.agShowDotChart = false
				})
				var hovDot *core.AGSpeedSample
				if m.agHoveredDotID > 0 {
					for i := range speed.Samples {
						if speed.Samples[i].ID == m.agHoveredDotID {
							hovDot = &speed.Samples[i]
							break
						}
					}
				}
				if hovDot != nil {
					p := "~"
					if hovDot.IsExact {
						p = ""
					}
					meta := fmt.Sprintf("%s · %s%d tok/s · %s tokens",
						hovDot.Timestamp.Local().Format("15:04"), p, int(math.Round(hovDot.TokensPerSec)),
						core.FormatMagnitude(hovDot.OutputTokens, zh))
					if hovDot.TTFTMs > 0 {
						meta += fmt.Sprintf(" · %s %.1fs", tr(zh, "首字", "TTFT"), float64(hovDot.TTFTMs)/1000.0)
					}
					meta += " · " + hovDot.ModelDisplayName
					ui.Text(c, meta).
						FontSize(10).TextColor(ColorSecondary).FontFeatures("tnum").SingleLine()
				} else {
					ui.Row(c).FillWidth().Children(func() {
						ui.Text(c, tr(zh, "1 小时前", "1h ago")).FontSize(9.5).TextColor(ColorTertiary).SingleLine()
						ui.Spacer(c)
						ui.Text(c, tr(zh, "点击图表切换折线", "Click to toggle sparkline")).FontSize(9.5).TextColor(ColorQuaternary).SingleLine()
						ui.Spacer(c)
						ui.Text(c, tr(zh, "现在", "Now")).FontSize(9.5).TextColor(ColorTertiary).SingleLine()
					})
				}
			})
		}

		if hasActiveCtx && st.Prefs.SpeedDisplay == core.DisplayDetailed {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Text(c, tr(zh, "活跃上下文", "Context")).FontSize(10.5).TextColor(ColorTertiary).SingleLine()
				ui.Spacer(c)
				ui.Text(c, fmt.Sprintf("%.1f%% · %s / %s", usedPct,
					core.FormatMagnitude(usedTokens, zh), core.FormatMagnitude(ctxSize, zh))).
					FontSize(10.5).TextColor(ColorSecondary).FontFeatures("tnum").SingleLine()
			})
		}
	})
}

func (m *PopoverModel) renderAGSpendSection(c *ui.Context, st service.ViewState, now time.Time, zh bool) {
	local := st.AG.LocalReport
	off := st.AG.OfficialReport
	money := core.NewMoneyFormatWithRates(st.Prefs.Currency, st.FXRates)
	span := st.Prefs.AGCostSpan
	if span == "" {
		span = core.SpanWeek
	}
	collapsed := st.Prefs.AGCollapsedSpend
	summary := local.SummaryFor(span)
	models := local.ModelsFor(span)

	var period *core.AGBillingPeriodInfo
	switch span {
	case core.SpanMonth:
		period = local.MonthPeriod
	case core.SpanWeek:
		period = local.WeekPeriod
	}

	ui.Column(c).FillWidth().Padding(12, 0).Gap(10).Children(func() {
		SectionHeader(c, "ag-sec-spend", tr(zh, "本期消耗", "Spend"), collapsed, func() {
			m.Store.UpdatePrefs(func(p *core.Preferences) { p.AGCollapsedSpend = !p.AGCollapsedSpend })
		}, func() {
			if collapsed {
				ui.Row(c).Gap(4).Children(func() {
					ui.Text(c, spanShortTitle(span, zh)).FontSize(10.5).TextColor(ColorTertiary).SingleLine()
					ui.Text(c, money.Format(summary.EstimatedCostUSD)).FontSize(10.5).FontWeight(500).
						TextColor(ColorSecondary).FontFeatures("tnum").SingleLine()
				})
				return
			}
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				activeEmail := strings.TrimSpace(st.AG.ActiveEmail)
				if activeEmail == "" {
					activeEmail = strings.TrimSpace(off.Email)
				}
				if activeEmail != "" || st.AG.HasMultipleAccounts {
					renderAGSpendScopeChip(c, m.Store, activeEmail, st.Prefs.AGSpendAllAccounts, st.AG.LocalAccountFiltered, zh)
				}
				if span == core.SpanMonth && period == nil {
					btn := ui.Row(c.Key("ag-set-bday")).Cursor(ui.CursorPointer)
					if btn.Clicked() && m.Actions.OpenSettings != nil {
						m.Actions.OpenSettings()
					}
					btn.Children(func() {
						ui.Text(c, tr(zh, "设置订阅日…", "Set billing day…")).FontSize(10.5).FontWeight(500).TextColor(ColorAGAccent).SingleLine()
					})
					return
				}
				if period != nil {
					ui.Text(c, core.FormatPeriodRange(period.Start, period.End.Add(time.Second), zh)).
						FontSize(10.5).TextColor(ColorTertiary).FontFeatures("tnum").SingleLine()
				} else {
					ui.Text(c, core.FormatDayWithWeekday(local.UpdatedAt, zh)).
						FontSize(10.5).TextColor(ColorTertiary).FontFeatures("tnum").SingleLine()
				}
			})
		})

		if collapsed {
			return
		}

		selIdx := 1
		switch span {
		case core.SpanMonth:
			selIdx = 0
		case core.SpanWeek:
			selIdx = 1
		case core.SpanDay:
			selIdx = 2
		}
		SegmentedTabs(c, "ag-spend-tabs", []string{
			tr(zh, "本月周期", "This month"),
			tr(zh, "本周期", "This week"),
			tr(zh, "每日", "Today"),
		}, selIdx, true, func(idx int) {
			m.Store.UpdatePrefs(func(p *core.Preferences) {
				p.AGCostSpan = core.AllCostSpans[idx]
			})
		})

		// Spend Projection:
		// - SpanMonth: exact-elapsed run-rate (or trailing 7d average during days 1..3), never weekly quota cap.
		// - SpanWeek: calibrated full-week Gemini capacity (remaining = (1 - u) * fullWeek) or run-rate fallback.
		var proj *core.AGSpendProjection
		projIsCalibrated := false
		if span == core.SpanMonth {
			proj = core.ProjectAGMonth(summary, period, local.Trailing7dCostUSD, local.Trailing7dTokens)
		} else if span == core.SpanWeek {
			var calCost float64
			var calTok int64
			if cal := st.AG.WeeklyQuotaEstimate; cal != nil && cal.FullCostUSD > 0 {
				calCost = cal.FullCostUSD
				calTok = cal.FullTokens
				projIsCalibrated = !cal.UsedPriorOnly
			} else if st.AG.SavedFullWeekCostUSD > 0 {
				calCost = st.AG.SavedFullWeekCostUSD
				calTok = st.AG.SavedFullWeekTokens
			}
			var wkUsed *float64
			wkElapsed := false
			if off.PrimaryWeekly != nil {
				u := off.PrimaryWeekly.UsedFraction
				wkUsed = &u
				wkElapsed = off.PrimaryWeekly.IsResetElapsed
			}
			proj = core.ProjectAGWeekWithCalibrationSpend(summary, period, calCost, calTok, wkUsed, off.IsStale, wkElapsed, st.AG.CalibrationWeekGeminiCostUSD)
		}

		// Big amount + projected + 14-day bars
		ui.Row(c).FillWidth().AlignItems(ui.End).Gap(8).Children(func() {
			ui.Column(c).Grow(1).Gap(4).Children(func() {
				ui.Row(c).AlignItems(ui.Baseline).Gap(6).Children(func() {
					amtBtn := ui.Row(c.Key("ag-spend-amt")).AlignItems(ui.Baseline).Cursor(ui.CursorPointer)
					if amtBtn.Clicked() {
						m.Store.UpdatePrefs(func(pr *core.Preferences) {
							idx := 0
							for i, cur := range core.AllCurrencies {
								if cur == pr.Currency {
									idx = i
									break
								}
							}
							pr.Currency = core.AllCurrencies[(idx+1)%len(core.AllCurrencies)]
						})
					}
					amtBtn.Tooltip(tr(zh, "API 等价花费估算（按公开单价折算本地对话日志）。点击金额切换货币。",
						"API-equivalent spend estimate from local logs. Click amount to cycle currency."))
					amtBtn.Children(func() {
						ui.Text(c, money.Format(summary.EstimatedCostUSD)).FontSize(26).FontWeight(600).LetterSpacing(-0.4).TextColor(ColorText).FontFeatures("tnum").SingleLine()
					})

					if proj != nil {
						projTip := tr(zh,
							fmt.Sprintf("按当前节奏预计：%s · ~%s tokens\n按本周期日均消耗推算。",
								money.Whole(proj.CostUSD), core.FormatMagnitude(proj.Tokens, zh)),
							fmt.Sprintf("Projected at current pace: %s · ~%s tokens\nExtrapolated from current daily pace.",
								money.Whole(proj.CostUSD), core.FormatMagnitude(proj.Tokens, zh)))
						if !proj.IsRunRate {
							if projIsCalibrated {
								projTip = tr(zh,
									fmt.Sprintf("满额预计用量：%s · ~%s tokens\n结合多点斜率与历史周期先验推算用满 100%% 周额度时的大致总量，仅供体感参考。",
										money.Whole(proj.CostUSD), core.FormatMagnitude(proj.Tokens, zh)),
									fmt.Sprintf("Projected full-limit usage: %s · ~%s tokens\nCalibrated from active-cycle slope and prior-cycle history assuming 100%% weekly quota usage.",
										money.Whole(proj.CostUSD), core.FormatMagnitude(proj.Tokens, zh)))
							} else {
								projTip = tr(zh,
									fmt.Sprintf("满额预计用量：%s · ~%s tokens\n沿用历史周期满额基准估算用满 100%% 时的大致总量，仅供体感参考。",
										money.Whole(proj.CostUSD), core.FormatMagnitude(proj.Tokens, zh)),
									fmt.Sprintf("Projected full-limit usage: %s · ~%s tokens\nUsing historical weekly full-quota prior.",
										money.Whole(proj.CostUSD), core.FormatMagnitude(proj.Tokens, zh)))
							}
						} else if span == core.SpanWeek {
							projTip = tr(zh,
								fmt.Sprintf("按当前节奏预计：%s · ~%s tokens\n本周有效配额样本尚不足，暂按本周期日均消耗推算；累计到 ≥ 2%% 用量与 5 次请求后自动切换为官方配额校准模型。",
									money.Whole(proj.CostUSD), core.FormatMagnitude(proj.Tokens, zh)),
								fmt.Sprintf("Projected at current pace: %s · ~%s tokens\nNot enough weekly quota samples yet; extrapolated from current daily pace until ≥ 2%% usage and 5 requests.",
									money.Whole(proj.CostUSD), core.FormatMagnitude(proj.Tokens, zh)))
						}
						ui.Text(c, tr(zh, "预计 "+money.Whole(proj.CostUSD), "→ "+money.Whole(proj.CostUSD))).
							FontSize(12).FontWeight(500).TextColor(ColorTertiary).FontFeatures("tnum").SingleLine().Tooltip(projTip)
					}
				})

				if m.agHoveredBar >= 0 && m.agHoveredBar < len(local.DailyTrend) {
					d := local.DailyTrend[m.agHoveredBar]
					ui.Text(c, fmt.Sprintf("%s · %s · %s", core.FormatDayWithWeekday(d.Date, zh),
						core.FormatMagnitude(d.TotalTokens(), zh), money.Format(d.EstimatedCostUSD))).
						FontSize(10.5).TextColor(ColorTertiary).FontFeatures("tnum").SingleLine()
				} else if summary.HasUnpricedModels() {
					ui.Text(c, tr(zh, "含未定价模型: "+strings.Join(summary.UnpricedModels, ", "),
						"Includes unpriced: "+strings.Join(summary.UnpricedModels, ", "))).
						FontSize(10).TextColor(ColorWarning).SingleLine()
				} else if period != nil {
					dayLbl := tr(zh, fmt.Sprintf("第 %d / %d 天", period.CurrentDay, period.TotalDays),
						fmt.Sprintf("Day %d of %d", period.CurrentDay, period.TotalDays))
					extra := ""
					if proj != nil {
						extra = " · " + tr(zh, "预计还剩 "+money.Whole(proj.RemainingCostUSD), money.Whole(proj.RemainingCostUSD)+" left")
					} else if summary.CacheSavingsUSD > 0 {
						extra = " · " + tr(zh, "省 "+money.Format(summary.CacheSavingsUSD), "Saved "+money.Format(summary.CacheSavingsUSD))
					}
					ui.Text(c, dayLbl+extra).FontSize(10.5).TextColor(ColorTertiary).FontFeatures("tnum").SingleLine()
				} else {
					ui.Text(c, tr(zh, "当天", "Today")).FontSize(10.5).TextColor(ColorTertiary).SingleLine()
				}
			})

			if st.Prefs.SpendDisplay == core.DisplayDetailed && len(local.DailyTrend) > 0 {
				vals := make([]float64, len(local.DailyTrend))
				for i, d := range local.DailyTrend {
					vals[i] = float64(d.TotalTokens())
				}
				MiniBarsColored(c, "ag-spend-bars", vals, len(vals)-1, -1, ColorAGAccent, &m.agHoveredBar)
			}
		})

		if st.Prefs.SpendDisplay == core.DisplayCompact {
			return
		}

		// Summary stats row: 总 Tokens | 请求 | 今日
		totTip := fmt.Sprintf("%s tokens", core.FormatGrouped(summary.TotalTokens()))
		if summary.ThinkingTokens > 0 && summary.OutputTokens > 0 {
			thinkPct := core.FormatPercent(float64(summary.ThinkingTokens)/float64(summary.OutputTokens), 1)
			totTip += "\n" + tr(zh,
				fmt.Sprintf("思考 Token: %s（占输出 %s）", core.FormatGrouped(summary.ThinkingTokens), thinkPct),
				fmt.Sprintf("Thinking: %s (%s of output)", core.FormatGrouped(summary.ThinkingTokens), thinkPct))
		}
		ui.Row(c).FillWidth().AlignItems(ui.Baseline).Children(func() {
			ui.Row(c).Gap(5).AlignItems(ui.Baseline).Children(func() {
				ui.Text(c, tr(zh, "总 Tokens", "Tokens")).FontSize(10.5).TextColor(ColorTertiary).SingleLine()
				ui.Text(c, core.FormatMagnitude(summary.TotalTokens(), zh)).FontSize(12.5).FontWeight(500).TextColor(ColorText).FontFeatures("tnum").SingleLine()
			}).Tooltip(totTip)
			ui.Spacer(c)
			ui.Row(c).Gap(5).AlignItems(ui.Baseline).Children(func() {
				ui.Text(c, tr(zh, "请求", "Requests")).FontSize(10.5).TextColor(ColorTertiary).SingleLine()
				ui.Text(c, tr(zh, core.FormatGrouped(int64(summary.RequestCount))+" 次", core.FormatGrouped(int64(summary.RequestCount)))).
					FontSize(12.5).FontWeight(500).TextColor(ColorText).FontFeatures("tnum").SingleLine()
			})
			ui.Spacer(c)
			todayRow := ui.Row(c).Gap(5).AlignItems(ui.Baseline).Children(func() {
				ui.Text(c, tr(zh, "今日", "Today")).FontSize(10.5).TextColor(ColorTertiary).SingleLine()
				ui.Text(c, money.Format(local.Today.EstimatedCostUSD)).FontSize(12.5).FontWeight(500).TextColor(ColorText).FontFeatures("tnum").SingleLine()
			})
			if local.WeekPeriod != nil {
				loc := now.Location()
				ws := local.WeekPeriod.Start.In(loc)
				nl := now.In(loc)
				if ws.Year() == nl.Year() && ws.Month() == nl.Month() && ws.Day() == nl.Day() {
					hm := ws.Format("15:04")
					todayRow.Tooltip(tr(zh,
						fmt.Sprintf("「今日」从今天 00:00 起算；「本周期」从今天周额度重置时间（%s）起算，因此今日金额可能大于本周期。", hm),
						fmt.Sprintf("Today starts at 00:00, while This week started at today's quota reset (%s), so Today may exceed This week.", hm)))
				}
			}
		})

		// 3-column token breakdown with colored dots (matching Antigravity transcript schema)
		var outExtraTip string
		if summary.ThinkingTokens > 0 && summary.OutputTokens > 0 {
			thinkPct := core.FormatPercent(float64(summary.ThinkingTokens)/float64(summary.OutputTokens), 1)
			outExtraTip = tr(zh,
				fmt.Sprintf("其中思考 Token: %s（%s）", core.FormatGrouped(summary.ThinkingTokens), thinkPct),
				fmt.Sprintf("Incl. thinking: %s (%s)", core.FormatGrouped(summary.ThinkingTokens), thinkPct))
		}
		ui.Row(c).FillWidth().AlignItems(ui.Start).Children(func() {
			renderAGTokenCol(c, "ag-tk-in", tr(zh, "新增输入", "Input"), ColorInputTok, summary.UncachedInputTokens, "", zh)
			renderAGTokenCol(c, "ag-tk-out", tr(zh, "输出", "Output"), ColorOutputTok, summary.OutputTokens, outExtraTip, zh)
			renderAGTokenCol(c, "ag-tk-cr", tr(zh, "缓存命中", "Cache read"), ColorAGAccent, summary.CacheReadTokens, "", zh)
		})

		// Cache hit rate bar
		hitRate := summary.CacheHitRate()
		ui.Column(c).FillWidth().Gap(3).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Baseline).Gap(6).Children(func() {
				ui.Text(c, tr(zh, "缓存命中率", "Cache hit rate")).FontSize(12.5).TextColor(ColorText).SingleLine()
				ui.Spacer(c)
				if summary.CacheSavingsUSD > 0 {
					ui.Text(c, tr(zh, "省 "+money.Format(summary.CacheSavingsUSD), "Saved "+money.Format(summary.CacheSavingsUSD))).
						FontSize(10.5).TextColor(ColorTertiary).FontFeatures("tnum").SingleLine()
				}
				hitTxt := "--"
				if summary.TotalInputTokens() > 0 {
					hitTxt = core.FormatPercent(hitRate, 1)
				}
				ui.Text(c, hitTxt).FontSize(12.5).FontWeight(500).TextColor(ColorText).FontFeatures("tnum").SingleLine()
			})
			ThinBar(c, "ag-cache-hit-bar", hitRate, ui.RGBA(255, 255, 255, 0.45), nil, false, nil)
		})

		// Top 2 + Other model breakdown (sorted by cost, largest-remainder rounding)
		if len(models) > 0 {
			m.renderAGModelList(c, models, summary.EstimatedCostUSD, money, zh)
		}
	})
}

func renderAGTokenCol(c *ui.Context, key, label string, dotColor ui.Color, tokens int64, extraTip string, zh bool) {
	col := ui.Column(c.Key(key)).Grow(1).Gap(4)
	tip := fmt.Sprintf("%s: %s tokens", label, core.FormatGrouped(tokens))
	if extraTip != "" {
		tip += "\n" + extraTip
	}
	col.Tooltip(tip)
	col.Children(func() {
		ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
			ui.Box(c).Size(5, 5).Radius(2.5).Background(dotColor)
			ui.Text(c, label).FontSize(10.5).TextColor(ColorTertiary).SingleLine()
		})
		ui.Text(c, core.FormatMagnitude(tokens, zh)).FontSize(13).FontWeight(500).TextColor(ColorText).FontFeatures("tnum").SingleLine()
	})
}

func (m *PopoverModel) renderAGModelList(c *ui.Context, models []core.AGModelUsageSummary, totalCostUSD float64, money core.MoneyFormat, zh bool) {
	lines := core.BuildAGModelLines(models, totalCostUSD, money, zh)
	if len(lines) == 0 {
		return
	}
	ui.Column(c).FillWidth().Gap(5).Margin(2, 0, 0, 0).Children(func() {
		for _, line := range lines {
			row := ui.Row(c.Key("ag-mod-"+line.Key)).FillWidth().Gap(8).AlignItems(ui.Center)
			if line.IsOther {
				tipLines := []string{tr(zh, fmt.Sprintf("其他 %d 个模型", len(line.Models)), fmt.Sprintf("%d other models", len(line.Models)))}
				for _, sub := range line.Models {
					costTxt := tr(zh, "未定价", "Unpriced")
					if sub.EstimatedCostUSD != nil {
						costTxt = money.Format(*sub.EstimatedCostUSD)
					}
					tipLines = append(tipLines, fmt.Sprintf("%s · %s · %s tokens",
						sub.DisplayName, costTxt, core.FormatMagnitude(sub.TotalTokens(), zh)))
					if sub.HasNonSoloSources() {
						srcLimit := min(2, len(sub.SourceBreakdown))
						var srcParts []string
						for i := 0; i < srcLimit; i++ {
							src := sub.SourceBreakdown[i]
							pct := core.FormatPercent(src.Share, 1)
							nm := src.Mode.DisplayName(zh)
							if src.Mode != core.AGCollabSolo {
								srcParts = append(srcParts, tr(zh,
									fmt.Sprintf("%s %s（%d 子会话）", nm, pct, src.ConversationCount),
									fmt.Sprintf("%s %s (%d sub)", nm, pct, src.ConversationCount)))
							} else {
								srcParts = append(srcParts, fmt.Sprintf("%s %s", nm, pct))
							}
						}
						tipLines = append(tipLines, "  "+tr(zh, "来源：", "Source: ")+strings.Join(srcParts, " · "))
					}
				}
				row.Tooltip(strings.Join(tipLines, "\n"))
			} else if len(line.Models) == 1 {
				mod := line.Models[0]
				tipLines := []string{
					mod.DisplayName,
					fmt.Sprintf("%s: %s · %s: %s · %s: %s",
						tr(zh, "输入", "In"), core.FormatMagnitude(mod.UncachedInputTokens, zh),
						tr(zh, "输出", "Out"), core.FormatMagnitude(mod.OutputTokens, zh),
						tr(zh, "缓存", "Cache"), core.FormatMagnitude(mod.CacheReadTokens, zh)),
					fmt.Sprintf("%s: %s · %s: %d",
						tr(zh, "命中率", "Cache"), core.FormatPercent(mod.CacheHitRate(), 1),
						tr(zh, "请求", "Reqs"), mod.RequestCount),
				}
				if mod.ThinkingTokens > 0 && mod.OutputTokens > 0 {
					thinkPct := core.FormatPercent(float64(mod.ThinkingTokens)/float64(mod.OutputTokens), 1)
					tipLines = append(tipLines, tr(zh,
						fmt.Sprintf("思考 Token: %s（占输出 %s）", core.FormatMagnitude(mod.ThinkingTokens, zh), thinkPct),
						fmt.Sprintf("Thinking: %s (%s of output)", core.FormatMagnitude(mod.ThinkingTokens, zh), thinkPct)))
				}
				if mod.CacheSavingsUSD != nil && *mod.CacheSavingsUSD > 0 {
					tipLines = append(tipLines, tr(zh, "缓存节省: ", "Cache saved: ")+money.Format(*mod.CacheSavingsUSD))
				}
				if mod.HasNonSoloSources() {
					srcLimit := min(3, len(mod.SourceBreakdown))
					for i := 0; i < srcLimit; i++ {
						src := mod.SourceBreakdown[i]
						pct := core.FormatPercent(src.Share, 1)
						nm := src.Mode.DisplayName(zh)
						lbl := nm
						if i == 0 {
							lbl = tr(zh, "来源 · ", "Source · ") + nm
						}
						cntTxt := tr(zh, fmt.Sprintf("%d 会话", src.ConversationCount), fmt.Sprintf("%d sess", src.ConversationCount))
						tipLines = append(tipLines, fmt.Sprintf("%s: %s · %s", lbl, pct, cntTxt))
					}
				}
				row.Tooltip(strings.Join(tipLines, "\n"))
			}
			row.Children(func() {
				ui.Text(c, line.Name).FontSize(11.5).TextColor(ColorSecondary).SingleLine().Grow(1)
				ui.Text(c, line.Share).Width(44).TextAlign(ui.End).FontSize(11.5).TextColor(ColorTertiary).FontFeatures("tnum").SingleLine()
				if line.Priced {
					ui.Text(c, line.Amount).MinWidth(60).TextAlign(ui.End).FontSize(11.5).TextColor(ColorText).FontFeatures("tnum").SingleLine()
				} else {
					ui.Text(c, tr(zh, "未定价", "Unpriced")).MinWidth(60).TextAlign(ui.End).FontSize(10.5).TextColor(ColorWarning).SingleLine()
				}
			})
		}
	})
}

func renderAGSpendScopeChip(c *ui.Context, store *service.Store, email string, showAll, isFiltered, zh bool) {
	label := tr(zh, "当前账号", "Account")
	bg := ColorPillBg
	fg := ColorSecondary
	if showAll {
		label = tr(zh, "全部账号", "All")
	} else if isFiltered {
		bg = ColorAGAccent.Alpha(0.16)
		fg = ColorAGAccent
	}

	tip := tr(zh,
		"本地统计范围：当前账号（启用分账号时间线后按切号时间段隔离）。点击切换为本机全部账号。",
		"Local spend scope: Current account (isolated by account switch timeline). Click to show all accounts.")
	if showAll {
		tip = tr(zh,
			"本地统计范围：本机全部账号（包含历史与切号前日志）。点击切回当前账号隔离统计。",
			"Local spend scope: All accounts on this machine. Click to isolate to the active account.")
	}
	if e := strings.TrimSpace(email); e != "" {
		tip = tr(zh, "当前账号: ", "Account: ") + e + "\n" + tip
	}

	btn := ui.Row(c.Key("ag-spend-scope")).Height(16).Padding(0, 6).Radius(8).Center().
		Background(bg).Cursor(ui.CursorPointer).Tooltip(tip)
	if btn.Clicked() {
		store.UpdatePrefs(func(p *core.Preferences) {
			p.AGSpendAllAccounts = !p.AGSpendAllAccounts
		})
	}
	btn.Children(func() {
		ui.Text(c, label).FontSize(10).FontWeight(500).TextColor(fg).SingleLine()
	})
}
