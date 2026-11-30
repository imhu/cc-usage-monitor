package appui

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"ccmonitor/internal/core"
	"ccmonitor/internal/service"
)

// shouldShowAGSafetyAudit decides whether the temporary background safety audit
// section should be rendered below Antigravity's Limits section.
func shouldShowAGSafetyAudit(st service.ViewState) bool {
	if st.Prefs.AGSafetyAuditDisplay == core.DisplayHidden {
		return false
	}
	if st.AG.SafetyAudit.HasAnyData() {
		return true
	}
	if core.IsAGGemini4Model(st.AG.OfficialReport.ActiveModelName) {
		return true
	}
	if st.AG.LocalReport.LatestContext != nil && core.IsAGGemini4Model(st.AG.LocalReport.LatestContext.Model) {
		return true
	}
	return core.IsAGGemini4Model(st.AG.LocalReport.OutputSpeed.LatestModelName)
}

func agAuditVisibleSummary(st service.ViewState, tab string) core.AGUsageWindowSummary {
	switch tab {
	case "5h":
		return st.AG.LocalReport.FiveHour
	case "week":
		return st.AG.LocalReport.Week
	default:
		return st.AG.LocalReport.Today
	}
}

func agAuditSeverityColor(audit core.AGSafetyAuditWindowSummary, visibleCostUSD float64) ui.Color {
	if audit.RateLimit429Count > 0 || audit.Stage3ParentFallbackCalls > 0 {
		return ColorCritical
	}
	share := audit.OverheadShare(visibleCostUSD)
	if share >= 0.45 {
		return ColorCritical
	}
	if share >= 0.25 {
		return ColorWarning
	}
	if audit.HasCloudOverhead() {
		return ColorAGAccent
	}
	return ColorAGSafeGreen
}

func formatAGAuditMultiplier(audit core.AGSafetyAuditWindowSummary, visibleCostUSD float64) string {
	if !audit.HasCloudOverhead() || audit.EstimatedCostUSD <= 1e-6 {
		return "1.00×"
	}
	if mult, ok := audit.BurnMultiplier(visibleCostUSD); ok {
		if mult >= 10 {
			return fmt.Sprintf("%.1f×", mult)
		}
		return fmt.Sprintf("%.2f×", mult)
	}
	return fmt.Sprintf("S3 %d", audit.Stage3Calls)
}

func compactAuditChars(n int) string {
	if n >= 1_000_000 {
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000.0)
	}
	if n >= 1_000 {
		return fmt.Sprintf("%.1fk", float64(n)/1_000.0)
	}
	return fmt.Sprintf("%d", n)
}

func formatAuditDuration(sec float64) string {
	if sec < 60 {
		return fmt.Sprintf("%.0fs", sec)
	}
	return fmt.Sprintf("%.1fm", sec/60.0)
}

func (m *PopoverModel) renderAGSafetyAuditSection(c *ui.Context, st service.ViewState, _ time.Time, zh bool) {
	tab := st.Prefs.AGSafetyAuditTab
	if tab != "5h" && tab != "today" && tab != "week" {
		tab = "today"
	}
	audit := st.AG.SafetyAudit.WindowForTab(tab)
	visible := agAuditVisibleSummary(st, tab)
	isSimple := st.Prefs.AGSafetyAuditDisplay == core.DisplayCompact
	collapsed := st.Prefs.AGCollapsedSafetyAudit || isSimple
	sevCol := agAuditSeverityColor(audit, visible.EstimatedCostUSD)
	money := core.NewMoneyFormatWithRates(st.Prefs.Currency, st.FXRates)
	tipText := agAuditDetailTooltip(audit, visible, st.AG.OfficialReport, tab, money, zh)

	vPad := float32(10)
	if collapsed {
		vPad = 8.5
	}

	ui.Column(c).FillWidth().Padding(vPad, 0).Gap(8).Children(func() {
		// Header: collapsible title + inline summary + [5h | 今日 | 本周] capsule switcher
		ui.Row(c).FillWidth().Height(22).AlignItems(ui.Center).Gap(6).Children(func() {
			chev := IconChevDn
			if collapsed {
				chev = IconChevRt
			}
			hdrBtn := ui.Row(c.Key("ag-audit-hdr")).Height(22).AlignItems(ui.Center).Gap(5).Cursor(ui.CursorPointer)
			if hdrBtn.Clicked() {
				m.Store.UpdatePrefs(func(p *core.Preferences) {
					if isSimple {
						p.AGSafetyAuditDisplay = core.DisplayDetailed
						p.AGCollapsedSafetyAudit = false
					} else {
						p.AGCollapsedSafetyAudit = !p.AGCollapsedSafetyAudit
					}
				})
			}
			hdrBtn.Children(func() {
				ui.Text(c, tr(zh, "后台审查损耗", "Safety audit")).
					FontSize(11.5).FontWeight(500).TextColor(ColorSecondary).SingleLine()
				ui.Icon(c, chev).FontSize(10).TextColor(ColorTertiary)
			})

			ui.Spacer(c)

			if collapsed {
				summaryBox := ui.Row(c.Key("ag-audit-col-sum")).Gap(4.5).AlignItems(ui.Center).Tooltip(tipText)
				summaryBox.Children(func() {
					if !audit.HasCloudOverhead() {
						ui.Text(c, "1.00×").FontSize(10.5).FontWeight(500).TextColor(ColorAGSafeGreen).FontFeatures("tnum").SingleLine()
					} else {
						ui.Box(c).Size(5, 5).Radius(2.5).Background(sevCol)
						ui.Text(c, formatAGAuditMultiplier(audit, visible.EstimatedCostUSD)).
							FontSize(10.5).FontWeight(600).TextColor(sevCol).FontFeatures("tnum").SingleLine()
						ui.Text(c, "·").FontSize(10).TextColor(ColorQuaternary).SingleLine()
						if audit.RateLimit429Count > 0 {
							ui.Text(c, fmt.Sprintf("429×%d", audit.RateLimit429Count)).
								FontSize(10.5).FontWeight(500).TextColor(ColorCritical).FontFeatures("tnum").SingleLine()
						} else if audit.Stage3Calls > 0 {
							ui.Text(c, tr(zh, fmt.Sprintf("%d次", audit.Stage3Calls), fmt.Sprintf("%d", audit.Stage3Calls))).
								FontSize(10.5).TextColor(ColorSecondary).FontFeatures("tnum").SingleLine()
						} else {
							ui.Text(c, tr(zh, fmt.Sprintf("S2 %d次", audit.Stage2Calls), fmt.Sprintf("S2 %d", audit.Stage2Calls))).
								FontSize(10.5).TextColor(ColorSecondary).FontFeatures("tnum").SingleLine()
						}
					}
				})
			} else if audit.RateLimit429Count > 0 {
				badge := ui.Row(c.Key("ag-audit-429")).Gap(4).AlignItems(ui.Center).Tooltip(tipText)
				badge.Children(func() {
					ui.Box(c).Size(5, 5).Radius(2.5).Background(ColorCritical)
					ui.Text(c, fmt.Sprintf("429×%d", audit.RateLimit429Count)).
						FontSize(10).FontWeight(600).TextColor(ColorCritical).FontFeatures("tnum").SingleLine()
				})
			}

			renderAGAuditTabSwitcher(c, tab, zh, func(next string) {
				m.Store.UpdatePrefs(func(p *core.Preferences) { p.AGSafetyAuditTab = next })
			})
		})

		if collapsed {
			return
		}

		if !audit.HasCloudOverhead() {
			empty := ui.Row(c.Key("ag-audit-empty")).FillWidth().AlignItems(ui.Center).Tooltip(tipText)
			empty.Children(func() {
				ui.Text(c, tr(zh, "当前窗口无后台安全审查消耗", "No background safety audit burn in this window")).
					FontSize(11).TextColor(ColorTertiary).SingleLine()
				ui.Spacer(c)
				ui.Text(c, "1.00×").FontSize(11).FontWeight(500).TextColor(ColorAGSafeGreen).FontFeatures("tnum").SingleLine()
			})
			return
		}

		share := audit.OverheadShare(visible.EstimatedCostUSD)
		sharePctInt := int(math.Round(share * 100.0))
		multText := formatAGAuditMultiplier(audit, visible.EstimatedCostUSD)
		costStr := "+" + money.Format(audit.EstimatedCostUSD)

		var leftFoot string
		if audit.Stage3Calls > 0 {
			fpInt := int(math.Round(audit.Stage3FalsePositiveRate() * 100.0))
			avgStr := compactAuditChars(audit.Stage3AverageChars())
			if zh {
				leftFoot = fmt.Sprintf("S3 %d次 · 误报 %d%% · 均 %s", audit.Stage3Calls, fpInt, avgStr)
			} else {
				leftFoot = fmt.Sprintf("S3 %d · %d%% FP · avg %s", audit.Stage3Calls, fpInt, avgStr)
			}
		} else {
			avgS2 := "0"
			if audit.Stage2Calls > 0 {
				avgS2 = compactAuditChars(audit.Stage2InputChars / audit.Stage2Calls)
			}
			if zh {
				leftFoot = fmt.Sprintf("S2 预检 %d次 · 均 %s", audit.Stage2Calls, avgS2)
			} else {
				leftFoot = fmt.Sprintf("S2 %d checks · avg %s", audit.Stage2Calls, avgS2)
			}
		}
		rightFoot := "~" + core.FormatMagnitude(int64(audit.EstimatedInputTokens()), zh) + " tok"

		body := ui.Column(c.Key("ag-audit-body")).FillWidth().Gap(5).Tooltip(tipText)
		body.Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Baseline).Gap(6).Children(func() {
				ui.Text(c, tr(zh, "额外消耗", "Extra burn")).FontSize(12.5).TextColor(ColorText).SingleLine()
				shareTxt := fmt.Sprintf("%s · %d%%", costStr, sharePctInt)
				if zh {
					shareTxt = fmt.Sprintf("%s · 占 %d%%", costStr, sharePctInt)
				}
				costBtn := ui.Row(c.Key("ag-audit-cur")).AlignItems(ui.Baseline).Cursor(ui.CursorPointer)
				if costBtn.Clicked() {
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
				costBtn.Children(func() {
					ui.Text(c, shareTxt).FontSize(11).TextColor(ColorTertiary).FontFeatures("tnum").SingleLine()
				})
				ui.Spacer(c)
				ui.Text(c, multText).FontSize(12.5).FontWeight(600).TextColor(sevCol).FontFeatures("tnum").SingleLine()
			})

			agAuditDualBar(c, "ag-audit-bar", share, sevCol)

			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
				ui.Text(c, leftFoot).FontSize(10.5).TextColor(ColorTertiary).FontFeatures("tnum").SingleLine()
				ui.Spacer(c)
				ui.Text(c, rightFoot).FontSize(10.5).TextColor(ColorTertiary).FontFeatures("tnum").SingleLine()
			})

			if audit.RateLimit429Count > 0 || audit.Stage3ParentFallbackCalls > 0 {
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Margin(1, 0, 0, 0).Children(func() {
					ui.Box(c).Size(5, 5).Radius(2.5).Background(ColorCritical)
					ui.Text(c, agAuditAlertLineText(audit, zh)).FontSize(10.5).FontWeight(500).TextColor(ColorCritical).SingleLine()
					ui.Spacer(c)
					if sec := audit.TotalBlockedSeconds(); sec >= 1 {
						ui.Text(c, formatAuditDuration(sec)).FontSize(10.5).TextColor(ColorCritical.Alpha(0.85)).FontFeatures("tnum").SingleLine()
					}
				})
			}
		})
	})
}

func renderAGAuditTabSwitcher(c *ui.Context, active string, zh bool, onSelect func(string)) {
	type tabItem struct {
		id    string
		label string
	}
	tabs := []tabItem{
		{id: "5h", label: "5h"},
		{id: "today", label: tr(zh, "今日", "Today")},
		{id: "week", label: tr(zh, "本周", "Week")},
	}
	ui.Row(c.Key("ag-audit-tabs")).Padding(1.5).Gap(1).Radius(6).Background(ColorPillBg).AlignItems(ui.Center).Children(func() {
		for _, t := range tabs {
			item := t
			sel := active == item.id
			btn := ui.Row(c.Key("ag-at-"+item.id)).Padding(2, 6).Radius(4.5).Center().Cursor(ui.CursorPointer)
			if sel {
				btn.Background(ColorPillSel)
			}
			if btn.Clicked() && !sel && onSelect != nil {
				onSelect(item.id)
			}
			fg := ColorTertiary
			weight := 400
			if sel {
				fg = ColorText
				weight = 500
			}
			btn.Children(func() {
				ui.Text(c, item.label).FontSize(10).FontWeight(weight).TextColor(fg).SingleLine()
			})
		}
	})
}

func agAuditDualBar(c *ui.Context, key string, hiddenFraction float64, hiddenColor ui.Color) {
	frac := max(0.0, min(1.0, hiddenFraction))
	ui.Box(c.Key(key)).FillWidth().Height(4).Draw(func(p *ui.Painter, r ui.Rect) {
		p.Fill(r, ColorTrack, r.H/2)
		if r.W <= 0 {
			return
		}
		gap := float32(0)
		if frac > 0.01 && frac < 0.99 {
			gap = 1.5
		}
		usable := max(float32(0), r.W-gap)
		var hiddenW float32
		if frac > 0 {
			hiddenW = max(float32(4), usable*float32(frac))
		}
		visibleW := max(float32(0), usable-hiddenW)
		if visibleW > 0 {
			p.Fill(ui.Rect{X: r.X, Y: r.Y, W: visibleW, H: r.H}, ColorAGAccent.Alpha(0.75), r.H/2)
		}
		if hiddenW > 0 {
			p.Fill(ui.Rect{X: r.X + visibleW + gap, Y: r.Y, W: hiddenW, H: r.H}, hiddenColor, r.H/2)
		}
	})
}

func agAuditAlertLineText(audit core.AGSafetyAuditWindowSummary, zh bool) string {
	var parts []string
	if audit.RateLimit429Count > 0 {
		if zh {
			parts = append(parts, fmt.Sprintf("429 限流 %d 次", audit.RateLimit429Count))
		} else {
			parts = append(parts, fmt.Sprintf("%d× HTTP 429", audit.RateLimit429Count))
		}
	}
	if audit.Stage3ParentFallbackCalls > 0 {
		if zh {
			parts = append(parts, fmt.Sprintf("降级直审 %d 次", audit.Stage3ParentFallbackCalls))
		} else {
			parts = append(parts, fmt.Sprintf("%d forced S3", audit.Stage3ParentFallbackCalls))
		}
	}
	return strings.Join(parts, " · ")
}

func agAuditDetailTooltip(
	audit core.AGSafetyAuditWindowSummary,
	visible core.AGUsageWindowSummary,
	official core.AGOfficialQuotaReport,
	tab string,
	money core.MoneyFormat,
	zh bool,
) string {
	var winName string
	switch tab {
	case "5h":
		winName = tr(zh, "5h 窗口", "5-hour window")
	case "week":
		winName = tr(zh, "本周", "This week")
	default:
		winName = tr(zh, "今日", "Today")
	}

	multText := formatAGAuditMultiplier(audit, visible.EstimatedCostUSD)
	share := audit.OverheadShare(visible.EstimatedCostUSD)
	lines := []string{
		tr(zh, "后台安全审查额外损耗", "Background Safety Audit Overhead") + " · " + winName,
	}
	if audit.HasCloudOverhead() {
		lines = append(lines, fmt.Sprintf("%s: +%s (%s)",
			tr(zh, "额外 API 等效费用", "Extra API-equiv. cost"),
			money.Format(audit.EstimatedCostUSD), multText))
	} else {
		lines = append(lines, tr(zh, "额外 API 等效费用: $0.00 (1.00×)", "Extra API-equiv. cost: $0.00 (1.00×)"))
	}

	if audit.HasCloudOverhead() && share > 0 {
		var bucket *core.AGQuotaBucketEval
		if tab == "5h" {
			bucket = official.PrimaryFiveHour
		} else if tab == "week" {
			bucket = official.PrimaryWeekly
		}
		if bucket != nil && !bucket.IsResetElapsed && bucket.UsedFraction >= 0.01 {
			hiddenPct := max(1, int(math.Round(bucket.UsedFraction*100.0*share)))
			lines = append(lines, tr(zh,
				fmt.Sprintf("估算多消耗配额: ~%d%%（占总耗 %d%%）", hiddenPct, int(math.Round(share*100))),
				fmt.Sprintf("Est. quota drain: ~%d%% (%d%% of burn)", hiddenPct, int(math.Round(share*100)))))
		}
	}

	fpPct := "--"
	if audit.Stage3Calls > 0 {
		fpPct = fmt.Sprintf("%d%%", int(math.Round(audit.Stage3FalsePositiveRate()*100.0)))
	}
	lines = append(lines, tr(zh,
		fmt.Sprintf("S3 深度复审: %d 次 · 误报 %s", audit.Stage3Calls, fpPct),
		fmt.Sprintf("Stage 3 deep audit: %d · %s FP", audit.Stage3Calls, fpPct)))
	if audit.Stage3Calls > 0 {
		lines = append(lines, tr(zh,
			fmt.Sprintf("S3 均长 / 总字符: %s / %s", compactAuditChars(audit.Stage3AverageChars()), compactAuditChars(audit.Stage3InputChars)),
			fmt.Sprintf("S3 avg / total chars: %s / %s", compactAuditChars(audit.Stage3AverageChars()), compactAuditChars(audit.Stage3InputChars))))
	}
	lines = append(lines, tr(zh,
		fmt.Sprintf("S2 云端预检: %d 次 · %s", audit.Stage2Calls, compactAuditChars(audit.Stage2InputChars)),
		fmt.Sprintf("Stage 2 pre-check: %d · %s", audit.Stage2Calls, compactAuditChars(audit.Stage2InputChars))))
	lines = append(lines, tr(zh,
		fmt.Sprintf("429 / 强制降级: %d / %d 次", audit.RateLimit429Count, audit.Stage3ParentFallbackCalls),
		fmt.Sprintf("429 / forced fallback: %d / %d", audit.RateLimit429Count, audit.Stage3ParentFallbackCalls)))

	hiddenTokStr := "~" + core.FormatMagnitude(int64(audit.EstimatedInputTokens()), zh)
	if ratio, ok := audit.UncachedInputRatio(visible.UncachedInputTokens); ok {
		lines = append(lines, tr(zh,
			fmt.Sprintf("隐藏未缓存输入: %s tok（%.1f× 主对话新增）", hiddenTokStr, ratio),
			fmt.Sprintf("Hidden uncached input: %s tok (%.1f× visible new)", hiddenTokStr, ratio)))
	} else {
		lines = append(lines, tr(zh, "隐藏未缓存输入: ", "Hidden uncached input: ")+hiddenTokStr+" tok")
	}

	if audit.TotalBlockedSeconds() > 0 {
		lines = append(lines, tr(zh, "累计审查等待: ", "Blocked wait time: ")+formatAuditDuration(audit.TotalBlockedSeconds()))
	}
	if len(audit.TopStage1Reasons) > 0 {
		r := audit.TopStage1Reasons[0]
		lines = append(lines, tr(zh,
			fmt.Sprintf("主要 Stage 1 触发: %s (%d)", r.Reason, r.Count),
			fmt.Sprintf("Top S1 trigger: %s (%d)", r.Reason, r.Count)))
	}
	return strings.Join(lines, "\n")
}
