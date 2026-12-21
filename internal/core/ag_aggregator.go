package core

import (
	"math"
	"sort"
	"strings"
	"time"
)

type AGAggregateOptions struct {
	Topology              map[string]AGTopologyNode
	EvidenceByConv        map[string]map[AGTurnEvidenceKey]AGTurnTelemetryEvidence
	SwitchSignalsByConv   map[string]map[AGTurnEvidenceKey]AGTurnSwitchSignal
	EvidenceRevision       int
	ConversationTitles     map[string]string
	IncludeRoutingAnalysis bool
	Catalog                *AGCompiledCatalog
}

func AggregateAGUsage(records []AGTranscriptRecord, conversationCount int, now time.Time, officialWeeklyReset *time.Time, billingDay int) AGLocalUsageReport {
	return AggregateAGUsageFull(records, conversationCount, now, nil, officialWeeklyReset, billingDay, AGAggregateOptions{})
}

func AggregateAGUsageWithWindows(records []AGTranscriptRecord, conversationCount int, now time.Time, officialFiveHourReset, officialWeeklyReset *time.Time, billingDay int) AGLocalUsageReport {
	return AggregateAGUsageFull(records, conversationCount, now, officialFiveHourReset, officialWeeklyReset, billingDay, AGAggregateOptions{})
}

func advanceAGWeeklyReset(reset time.Time, now time.Time) time.Time {
	if reset.After(now) {
		return reset
	}
	const weekDur = 7 * 24 * time.Hour
	elapsed := now.Sub(reset)
	steps := int(elapsed/weekDur) + 1
	if steps < 1 {
		steps = 1
	}
	candidate := reset.Add(time.Duration(steps) * weekDur)
	for !candidate.After(now) {
		candidate = candidate.Add(weekDur)
	}
	return candidate
}

func AggregateAGUsageFull(records []AGTranscriptRecord, conversationCount int, now time.Time, officialFiveHourReset, officialWeeklyReset *time.Time, billingDay int, opts AGAggregateOptions) AGLocalUsageReport {
	loc := now.Location()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	var fiveHourStart time.Time
	if officialFiveHourReset != nil && officialFiveHourReset.After(now) {
		fiveHourStart = officialFiveHourReset.Add(-5 * time.Hour)
	} else {
		fiveHourStart = now.Add(-5 * time.Hour)
	}

	var weekStart, weekEnd time.Time
	if officialWeeklyReset != nil {
		nextReset := advanceAGWeeklyReset(*officialWeeklyReset, now)
		weekStart = nextReset.Add(-7 * 24 * time.Hour)
		weekEnd = nextReset.Add(-time.Second)
	} else {
		weekStart = now.Add(-7 * 24 * time.Hour)
		weekEnd = now
	}
	weekPeriod := makeAGPeriodInfo(weekStart, weekEnd, now, 7)

	monthBoundsStart, monthBoundsEnd, hasMonthPeriod := resolveAGBillingMonthBounds(now, billingDay, officialWeeklyReset)
	var monthPeriod *AGBillingPeriodInfo
	monthStartForRecords := now.Add(-30 * 24 * time.Hour)
	if hasMonthPeriod {
		mp := makeAGPeriodInfo(monthBoundsStart, monthBoundsEnd, now, 30)
		monthPeriod = &mp
		monthStartForRecords = monthBoundsStart
	}

	trailing7dStart := now.Add(-7 * 24 * time.Hour)
	var todayRecs, fiveHourRecs, weekRecs, trailing7dRecs, monthRecs, allValidRecs []AGTranscriptRecord
	var earliest *time.Time
	ctxCutoff := now.Add(-6 * time.Hour)
	var latestCtxRec *AGTranscriptRecord
	for _, r := range records {
		if r.Timestamp.After(now) {
			continue
		}
		allValidRecs = append(allValidRecs, r)
		if r.TotalInputTokens() > 0 && !r.Timestamp.Before(ctxCutoff) {
			if latestCtxRec == nil || !r.Timestamp.Before(latestCtxRec.Timestamp) {
				recCopy := r
				latestCtxRec = &recCopy
			}
		}
		if earliest == nil || r.Timestamp.Before(*earliest) {
			t := r.Timestamp
			earliest = &t
		}
		if !r.Timestamp.Before(todayStart) {
			todayRecs = append(todayRecs, r)
		}
		if !r.Timestamp.Before(fiveHourStart) {
			fiveHourRecs = append(fiveHourRecs, r)
		}
		if !r.Timestamp.Before(weekStart) {
			weekRecs = append(weekRecs, r)
		}
		if !r.Timestamp.Before(trailing7dStart) {
			trailing7dRecs = append(trailing7dRecs, r)
		}
		if !r.Timestamp.Before(monthStartForRecords) {
			monthRecs = append(monthRecs, r)
		}
	}

	trailing7dSummary := summarizeAGRecords(trailing7dRecs)

	var latestContext *AGContextEstimate
	if latestCtxRec != nil {
		usedTokens := latestCtxRec.TotalTokens()
		winSize := AGContextWindowSizeFor(latestCtxRec.Model)
		if usedTokens > 0 && winSize > 0 {
			pct := math.Min(100, math.Max(0, float64(usedTokens)/float64(winSize)*100.0))
			latestContext = &AGContextEstimate{
				UsedTokens:        usedTokens,
				ContextWindowSize: winSize,
				UsedPercentage:    pct,
				Model:             latestCtxRec.Model,
				ConversationID:    latestCtxRec.ConversationID,
				Timestamp:         latestCtxRec.Timestamp,
			}
		}
	}

	cat := opts.Catalog
	if cat == nil {
		cat = DefaultAGCatalogRegistry.Current()
	}

	var routingSummary *AGDashboardRoutingSummary
	var recentRoutingAnomalies []AGRoutingAlertCandidate
	var sessionRoutingHealth map[string]AGSessionRoutingHealth
	var sessionRoutingEvents map[string][]AGRoutingEvent
	var hardRoutingCandidates []AGRoutingAlertCandidate
	if opts.IncludeRoutingAnalysis {
		routingSummary, recentRoutingAnomalies, sessionRoutingHealth, sessionRoutingEvents, hardRoutingCandidates = analyzeAGAllSessionsRouting(
			allValidRecs,
			opts.EvidenceByConv,
			opts.SwitchSignalsByConv,
			opts.EvidenceRevision,
			opts.ConversationTitles,
			now,
			cat,
		)
	}

	return AGLocalUsageReport{
		Today:                      summarizeAGRecordsWithCatalog(todayRecs, cat),
		FiveHour:                   summarizeAGRecordsWithCatalog(fiveHourRecs, cat),
		Week:                       summarizeAGRecordsWithCatalog(weekRecs, cat),
		Month:                      summarizeAGRecordsWithCatalog(monthRecs, cat),
		AllTime:                    summarizeAGRecordsWithCatalog(allValidRecs, cat),
		EarliestRecordDate:         earliest,
		WeekPeriod:                 &weekPeriod,
		MonthPeriod:                monthPeriod,
		OutputSpeed:                EstimateAGOutputSpeed(records, now),
		LatestContext:              latestContext,
		ByModelMonth:               summarizeAGByModelWithTopologyAndCatalog(monthRecs, opts.Topology, cat),
		ByModelWeek:                summarizeAGByModelWithTopologyAndCatalog(weekRecs, opts.Topology, cat),
		ByModelToday:               summarizeAGByModelWithTopologyAndCatalog(todayRecs, opts.Topology, cat),
		DailyTrend:                 buildAGDailyTrendWithCatalog(records, now, 14, cat),
		ConversationCount:          conversationCount,
		TotalRecords:               len(records),
		UpdatedAt:                  now,
		Trailing7dCostUSD:          trailing7dSummary.EstimatedCostUSD,
		Trailing7dTokens:           trailing7dSummary.TotalTokens(),
		RoutingSummary:             routingSummary,
		RecentRoutingAnomalies:     recentRoutingAnomalies,
		SessionRoutingHealth:       sessionRoutingHealth,
		SessionRoutingEvents:       sessionRoutingEvents,
		HardRoutingAlertCandidates: hardRoutingCandidates,
	}
}

// ProjectAGMonth projects monthly spend strictly by current run-rate (never scaled from weekly quota cap).
// During the first 3 exact elapsed days, uses trailing 7x24h daily average when available.
func ProjectAGMonth(summary AGUsageWindowSummary, period *AGBillingPeriodInfo, trailing7dCostUSD float64, trailing7dTokens int64) *AGSpendProjection {
	if period == nil || period.TotalDays <= 0 || math.IsNaN(period.ElapsedDaysExact) || math.IsInf(period.ElapsedDaysExact, 0) ||
		math.IsNaN(summary.EstimatedCostUSD) || math.IsInf(summary.EstimatedCostUSD, 0) {
		return nil
	}
	total := float64(period.TotalDays)
	elapsed := math.Min(total, math.Max(0.0, period.ElapsedDaysExact))
	remDays := math.Max(0.0, total-elapsed)

	safeTokens := func(raw float64) int64 {
		if math.IsNaN(raw) || math.IsInf(raw, 0) {
			return 0
		}
		clamped := math.Max(0.0, math.Min(float64(math.MaxInt64/2), math.Round(raw)))
		return int64(clamped)
	}

	if elapsed >= 3.0 {
		if summary.EstimatedCostUSD <= 0 {
			return nil
		}
		dailyCost := summary.EstimatedCostUSD / elapsed
		dailyTok := float64(summary.TotalTokens()) / elapsed
		projCost := dailyCost * total
		projTok := dailyTok * total
		if math.IsNaN(projCost) || math.IsInf(projCost, 0) {
			return nil
		}
		return &AGSpendProjection{
			CostUSD:          projCost,
			Tokens:           safeTokens(projTok),
			RemainingCostUSD: math.Max(0.0, projCost-summary.EstimatedCostUSD),
			IsRunRate:        true,
		}
	}

	if isFinitePos(trailing7dCostUSD) {
		dailyCost := trailing7dCostUSD / 7.0
		dailyTok := float64(max(int64(0), trailing7dTokens)) / 7.0
		projCost := summary.EstimatedCostUSD + dailyCost*remDays
		projTok := float64(summary.TotalTokens()) + dailyTok*remDays
		if math.IsNaN(projCost) || math.IsInf(projCost, 0) {
			return nil
		}
		return &AGSpendProjection{
			CostUSD:          projCost,
			Tokens:           safeTokens(projTok),
			RemainingCostUSD: math.Max(0.0, projCost-summary.EstimatedCostUSD),
			IsRunRate:        true,
		}
	}

	if summary.EstimatedCostUSD <= 0 {
		return nil
	}
	denom := math.Max(elapsed, 1.0)
	scale := total / denom
	projCost := summary.EstimatedCostUSD * scale
	projTok := float64(summary.TotalTokens()) * scale
	if math.IsNaN(projCost) || math.IsInf(projCost, 0) {
		return nil
	}
	return &AGSpendProjection{
		CostUSD:          projCost,
		Tokens:           safeTokens(projTok),
		RemainingCostUSD: math.Max(0.0, projCost-summary.EstimatedCostUSD),
		IsRunRate:        true,
	}
}

// ProjectAGWeek projects weekly spend using calibrated full-week capacity when available
// (with remaining scaled by official remaining quota share), falling back to exact-elapsed run-rate.
func ProjectAGWeek(summary AGUsageWindowSummary, period *AGBillingPeriodInfo, calibratedFullCost float64, calibratedFullTokens int64, officialWeeklyUsed *float64, officialQuotaIsStale, officialWeeklyResetElapsed bool) *AGSpendProjection {
	return ProjectAGWeekWithCalibrationSpend(summary, period, calibratedFullCost, calibratedFullTokens, officialWeeklyUsed, officialQuotaIsStale, officialWeeklyResetElapsed, nil)
}

func ProjectAGWeekWithCalibrationSpend(summary AGUsageWindowSummary, period *AGBillingPeriodInfo, calibratedFullCost float64, calibratedFullTokens int64, officialWeeklyUsed *float64, officialQuotaIsStale, officialWeeklyResetElapsed bool, calibrationWeekGeminiCostUSD *float64) *AGSpendProjection {
	safeTokens := func(raw float64) int64 {
		if math.IsNaN(raw) || math.IsInf(raw, 0) {
			return 0
		}
		clamped := math.Max(0.0, math.Min(float64(math.MaxInt64/2), math.Round(raw)))
		return int64(clamped)
	}

	if isFinitePos(calibratedFullCost) {
		fullTok := max(int64(0), calibratedFullTokens)
		fallbackGemini := summary.GeminiCostUSD
		if calibrationWeekGeminiCostUSD != nil {
			fallbackGemini = *calibrationWeekGeminiCostUSD
		}
		var remaining float64
		if officialWeeklyUsed != nil && !officialQuotaIsStale && !officialWeeklyResetElapsed {
			u := *officialWeeklyUsed
			if !math.IsNaN(u) && !math.IsInf(u, 0) && u >= 0.0 && u <= 1.0 {
				remaining = math.Max(0.0, (1.0-u)*calibratedFullCost)
			} else {
				remaining = math.Max(0.0, calibratedFullCost-math.Max(0.0, fallbackGemini))
			}
		} else {
			remaining = math.Max(0.0, calibratedFullCost-math.Max(0.0, fallbackGemini))
		}
		return &AGSpendProjection{
			CostUSD:          calibratedFullCost,
			Tokens:           fullTok,
			RemainingCostUSD: remaining,
			IsRunRate:        false,
		}
	}

	if period == nil || period.TotalDays <= 0 || math.IsNaN(period.ElapsedDaysExact) || math.IsInf(period.ElapsedDaysExact, 0) ||
		!isFinitePos(summary.EstimatedCostUSD) {
		return nil
	}
	total := float64(period.TotalDays)
	elapsed := math.Min(total, math.Max(0.0, period.ElapsedDaysExact))
	denom := math.Max(elapsed, 1.0)
	scale := total / denom
	projCost := summary.EstimatedCostUSD * scale
	projTok := float64(summary.TotalTokens()) * scale
	if math.IsNaN(projCost) || math.IsInf(projCost, 0) {
		return nil
	}
	return &AGSpendProjection{
		CostUSD:          projCost,
		Tokens:           safeTokens(projTok),
		RemainingCostUSD: math.Max(0.0, projCost-summary.EstimatedCostUSD),
		IsRunRate:        true,
	}
}

const (
	agMinDecodeMs    = int64(100)
	agMaxDecodeSpeed = 10000.0
	agHeldWindowMs   = int64(1000)
	agHeldShare      = int64(4)
	agMinRankTokens  = int64(50)
)

func EstimateAGOutputSpeed(records []AGTranscriptRecord, now time.Time) AGSpeedSnapshot {
	oneHourAgo := now.Add(-time.Hour)
	fiveMinAgo := now.Add(-5 * time.Minute)

	var recent []AGTranscriptRecord
	for _, r := range records {
		if !r.Timestamp.Before(oneHourAgo) && !r.Timestamp.After(now) && r.OutputTokens > 0 {
			recent = append(recent, r)
		}
	}
	if len(recent) == 0 {
		return AGSpeedSnapshot{}
	}
	sort.Slice(recent, func(i, j int) bool {
		return recent[i].Timestamp.Before(recent[j].Timestamp)
	})

	latest := recent[len(recent)-1]
	lastAge := math.Max(0, now.Sub(latest.Timestamp).Seconds())
	isActive := lastAge <= 60.0

	// Pass 1: Prefer gen_metadata exact streamingMs telemetry when >= 3 exact replies or >= 50% of recent replies have StreamingMs > 0.
	var exactStream []AGTranscriptRecord
	for _, rec := range recent {
		if rec.StreamingMs > 0 {
			rate := float64(rec.OutputTokens) * 1000.0 / float64(rec.StreamingMs)
			if !math.IsNaN(rate) && !math.IsInf(rate, 0) && rate > 0 {
				exactStream = append(exactStream, rec)
			}
		}
	}
	if len(exactStream) >= 3 || (len(exactStream) > 0 && len(exactStream)*2 >= len(recent)) {
		samples := make([]AGSpeedSample, 0, len(exactStream))
		var tok1h, ms1h, tok5m, ms5m, ttftSum float64
		var ttftCount int
		for i, rec := range exactStream {
			rate := float64(rec.OutputTokens) * 1000.0 / float64(rec.StreamingMs)
			tok1h += float64(rec.OutputTokens)
			ms1h += float64(rec.StreamingMs)
			if !rec.Timestamp.Before(fiveMinAgo) {
				tok5m += float64(rec.OutputTokens)
				ms5m += float64(rec.StreamingMs)
			}
			if rec.TTFTMs > 0 || (rec.HasTTFT && rec.TTFTMs >= 0) {
				ttftSum += float64(rec.TTFTMs)
				ttftCount++
			}
			samples = append(samples, AGSpeedSample{
				ID:               i + 1,
				Timestamp:        rec.Timestamp,
				TokensPerSec:     rate,
				OutputTokens:     rec.OutputTokens,
				ModelDisplayName: AGModelDisplayName(rec.Model),
				TTFTMs:           rec.TTFTMs,
				DurationMs:       rec.StreamingMs,
				DecodeMs:         rec.StreamingMs,
				IsExact:          true,
			})
		}
		var avg5m, avg1h, avgTTFT *float64
		if ms5m > 0 {
			v := tok5m * 1000.0 / ms5m
			avg5m = &v
		}
		if ms1h > 0 {
			v := tok1h * 1000.0 / ms1h
			avg1h = &v
		}
		if ttftCount > 0 {
			v := ttftSum / float64(ttftCount)
			avgTTFT = &v
		}
		var medianTTFT *int64
		if ttfts := collectAGPositiveTTFTs(samples); len(ttfts) > 0 {
			v := medianInt64(ttfts)
			medianTTFT = &v
		}
		sparkStart := 0
		if len(samples) > 18 {
			sparkStart = len(samples) - 18
		}
		spark := make([]float64, 0, len(samples)-sparkStart)
		for i := sparkStart; i < len(samples); i++ {
			spark = append(spark, samples[i].TokensPerSec)
		}
		return AGSpeedSnapshot{
			Recent5mTokPerSec:  avg5m,
			Recent1hTokPerSec:  avg1h,
			Recent1hReplyCount: len(samples),
			LatestModelName:    AGModelDisplayName(latest.Model),
			Sparkline:          spark,
			Samples:            samples,
			IsRecentlyActive:   isActive,
			LastResponseAgeSec: &lastAge,
			MedianTTFTMs:       medianTTFT,
			AverageTTFTMs:      avgTTFT,
			ExactSampleCount:   len(samples),
			IsExact:            true,
		}
	}

	// Pass 2: Prefer exact DB decode timings (excluding TTFT) with burst filtering.
	var samples []AGSpeedSample
	for _, rec := range recent {
		switch {
		case rec.DecodeMs >= agMinDecodeMs:
			rate := float64(rec.OutputTokens) * 1000.0 / float64(rec.DecodeMs)
			if rate > agMaxDecodeSpeed || (rec.DecodeMs < agHeldWindowMs && rec.TTFTMs > agHeldShare*rec.DecodeMs) {
				continue
			}
			samples = append(samples, AGSpeedSample{
				Timestamp:        rec.Timestamp,
				TokensPerSec:     rate,
				OutputTokens:     rec.OutputTokens,
				ModelDisplayName: AGModelDisplayName(rec.Model),
				TTFTMs:           rec.TTFTMs,
				DurationMs:       rec.DurationMs,
				DecodeMs:         rec.DecodeMs,
				IsExact:          true,
			})
		case rec.OutputTokens >= 1000 && rec.DurationMs >= 1000:
			rate := float64(rec.OutputTokens) * 1000.0 / float64(rec.DurationMs)
			if rate > agMaxDecodeSpeed {
				continue
			}
			samples = append(samples, AGSpeedSample{
				Timestamp:        rec.Timestamp,
				TokensPerSec:     rate,
				OutputTokens:     rec.OutputTokens,
				ModelDisplayName: AGModelDisplayName(rec.Model),
				TTFTMs:           rec.TTFTMs,
				DurationMs:       rec.DurationMs,
				DecodeMs:         rec.DurationMs,
				IsExact:          true,
			})
		}
	}

	isExact := len(samples) > 0
	if !isExact {
		// Pass 3: Fallback to adjacent transcript turn gaps + per-model MAD outlier quarantine.
		type rawTurnSample struct {
			modelKey string
			sample   AGSpeedSample
		}
		var rawSamples []rawTurnSample
		byConv := map[string][]AGTranscriptRecord{}
		for _, r := range recent {
			byConv[r.ConversationID] = append(byConv[r.ConversationID], r)
		}
		for _, convRecs := range byConv {
			sort.Slice(convRecs, func(i, j int) bool {
				return convRecs[i].Timestamp.Before(convRecs[j].Timestamp)
			})
			for i, rec := range convRecs {
				var dt float64
				if i > 0 {
					dt = rec.Timestamp.Sub(convRecs[i-1].Timestamp).Seconds()
				} else {
					dt = math.Max(3.0, float64(rec.OutputTokens)/45.0)
				}
				if dt < 2.0 || dt > 90.0 {
					continue
				}
				rawSpeed := float64(rec.OutputTokens) / dt
				clamped := math.Max(5.0, math.Min(220.0, rawSpeed))
				rawSamples = append(rawSamples, rawTurnSample{
					modelKey: NormalizeAGPricingKey(rec.Model),
					sample: AGSpeedSample{
						Timestamp:        rec.Timestamp,
						TokensPerSec:     clamped,
						OutputTokens:     rec.OutputTokens,
						ModelDisplayName: AGModelDisplayName(rec.Model),
					},
				})
			}
		}
		byModelRates := map[string][]float64{}
		for _, rs := range rawSamples {
			byModelRates[rs.modelKey] = append(byModelRates[rs.modelKey], rs.sample.TokensPerSec)
		}
		upperBound := map[string]float64{}
		for mk, rates := range byModelRates {
			if len(rates) < 5 {
				continue
			}
			med := medianFloat64(rates)
			devs := make([]float64, len(rates))
			for i, v := range rates {
				devs[i] = math.Abs(v - med)
			}
			mad := medianFloat64(devs)
			upperBound[mk] = math.Max(8.0*med, med+12.0*mad)
		}
		for _, rs := range rawSamples {
			if bound, ok := upperBound[rs.modelKey]; ok && rs.sample.TokensPerSec > bound {
				continue
			}
			samples = append(samples, rs.sample)
		}
	}

	sort.Slice(samples, func(i, j int) bool {
		return samples[i].Timestamp.Before(samples[j].Timestamp)
	})
	for i := range samples {
		samples[i].ID = i + 1
	}

	var samples5m []AGSpeedSample
	for _, s := range samples {
		if !s.Timestamp.Before(fiveMinAgo) {
			samples5m = append(samples5m, s)
		}
	}

	var avg5m, avg1h *float64
	if r5m := pickAGRankRates(samples5m); len(r5m) > 0 {
		v := medianFloat64(r5m)
		avg5m = &v
	}
	if r1h := pickAGRankRates(samples); len(r1h) > 0 {
		v := medianFloat64(r1h)
		avg1h = &v
	}

	var medianTTFT *int64
	var avgTTFT *float64
	if ttfts := collectAGPositiveTTFTs(samples5m); len(ttfts) > 0 {
		v := medianInt64(ttfts)
		medianTTFT = &v
	} else if ttfts := collectAGPositiveTTFTs(samples); len(ttfts) > 0 {
		v := medianInt64(ttfts)
		medianTTFT = &v
	}
	if isExact {
		var ttftSum float64
		var ttftCnt int
		for _, s := range samples {
			if s.TTFTMs > 0 {
				ttftSum += float64(s.TTFTMs)
				ttftCnt++
			}
		}
		if ttftCnt > 0 {
			v := ttftSum / float64(ttftCnt)
			avgTTFT = &v
		}
	}

	sparkStart := 0
	if len(samples) > 18 {
		sparkStart = len(samples) - 18
	}
	spark := make([]float64, 0, len(samples)-sparkStart)
	for i := sparkStart; i < len(samples); i++ {
		spark = append(spark, samples[i].TokensPerSec)
	}

	exactCnt := 0
	if isExact {
		exactCnt = len(samples)
	}
	return AGSpeedSnapshot{
		Recent5mTokPerSec:  avg5m,
		Recent1hTokPerSec:  avg1h,
		Recent1hReplyCount: len(samples),
		LatestModelName:    AGModelDisplayName(latest.Model),
		Sparkline:          spark,
		Samples:            samples,
		IsRecentlyActive:   isActive,
		LastResponseAgeSec: &lastAge,
		MedianTTFTMs:       medianTTFT,
		AverageTTFTMs:      avgTTFT,
		ExactSampleCount:   exactCnt,
		IsExact:            isExact,
	}
}

func pickAGRankRates(samples []AGSpeedSample) []float64 {
	if len(samples) == 0 {
		return nil
	}
	ranked := make([]float64, 0, len(samples))
	all := make([]float64, 0, len(samples))
	for _, s := range samples {
		if s.TokensPerSec <= 0 {
			continue
		}
		all = append(all, s.TokensPerSec)
		if s.OutputTokens >= agMinRankTokens {
			ranked = append(ranked, s.TokensPerSec)
		}
	}
	if len(ranked) > 0 {
		return ranked
	}
	return all
}

func collectAGPositiveTTFTs(samples []AGSpeedSample) []int64 {
	var out []int64
	for _, s := range samples {
		if s.TTFTMs > 0 {
			out = append(out, s.TTFTMs)
		}
	}
	return out
}

func resolveAGBillingMonthBounds(now time.Time, billingDay int, clockRef *time.Time) (start, end time.Time, ok bool) {
	if billingDay < 1 || billingDay > 31 {
		return time.Time{}, time.Time{}, false
	}
	h, m, s := 0, 0, 0
	if clockRef != nil {
		locRef := clockRef.In(now.Location())
		h, m, s = locRef.Hour(), locRef.Minute(), locRef.Second()
	}
	rawStart, rawEnd := BillingInterval(now, billingDay, h, m, s)
	return rawStart, rawEnd.Add(-time.Second), true
}

func makeAGPeriodInfo(start, end, now time.Time, fallbackDays int) AGBillingPeriodInfo {
	totalSecs := math.Max(86400, end.Sub(start).Seconds()+1)
	totalDays := max(1, int(math.Round(totalSecs/86400.0)))
	if totalDays <= 0 {
		totalDays = fallbackDays
	}
	elapsedSecs := math.Max(0, now.Sub(start).Seconds())
	curDay := min(totalDays, max(1, int(math.Floor(elapsedSecs/86400.0))+1))
	elapsedDaysExact := math.Min(float64(totalDays), math.Max(0.0, elapsedSecs/86400.0))
	remSecs := math.Max(0, end.Sub(now).Seconds())
	remDays := max(0, int(math.Ceil(remSecs/86400.0)))
	return AGBillingPeriodInfo{
		Start:            start,
		End:              end,
		CurrentDay:       curDay,
		TotalDays:        totalDays,
		RemainingDays:    remDays,
		ElapsedDaysExact: elapsedDaysExact,
	}
}

// SummarizeAGGeminiWeekUntil aggregates only Gemini-quota-family records inside the current
// weekly window up to cutoffAt (or now), used for calibrating full-week Gemini quota estimates.
func SummarizeAGGeminiWeekUntil(records []AGTranscriptRecord, now time.Time, officialWeeklyReset, cutoffAt *time.Time) AGUsageWindowSummary {
	var weekStart time.Time
	if officialWeeklyReset != nil {
		nextReset := advanceAGWeeklyReset(*officialWeeklyReset, now)
		weekStart = nextReset.Add(-7 * 24 * time.Hour)
	} else {
		weekStart = now.Add(-7 * 24 * time.Hour)
	}
	effectiveCutoff := now
	if cutoffAt != nil && cutoffAt.Before(effectiveCutoff) {
		effectiveCutoff = *cutoffAt
	}
	var filtered []AGTranscriptRecord
	for _, r := range records {
		if r.Timestamp.Before(weekStart) || r.Timestamp.After(effectiveCutoff) {
			continue
		}
		if IsGeminiQuotaFamily(r.Model) {
			filtered = append(filtered, r)
		}
	}
	return summarizeAGRecords(filtered)
}

func summarizeAGRecords(records []AGTranscriptRecord) AGUsageWindowSummary {
	return summarizeAGRecordsWithCatalog(records, DefaultAGCatalogRegistry.Current())
}

func summarizeAGRecordsWithCatalog(records []AGTranscriptRecord, cat *AGCompiledCatalog) AGUsageWindowSummary {
	if cat == nil {
		cat = DefaultAGCatalogRegistry.Current()
	}
	var uncached, cacheRead, output, thinking, geminiUncached int64
	var costUSD, savingsUSD, geminiCostUSD float64
	unpricedMap := map[string]bool{}

	for _, r := range records {
		uncached += r.InputTokens
		cacheRead += r.CacheReadTokens
		output += r.OutputTokens
		if r.ThinkingTokens > 0 {
			thinking += r.ThinkingTokens
		}
		isGemini := cat.IsGeminiQuotaFamily(r.Model)
		if isGemini {
			geminiUncached += r.InputTokens
		}
		if p := cat.PriceForAt(r.Model, r.Timestamp); p != nil {
			recCost := p.CostUSD(r.InputTokens, r.CacheReadTokens, r.OutputTokens)
			costUSD += recCost
			if isGemini {
				geminiCostUSD += recCost
			}
			savingsUSD += p.CacheSavingsUSD(r.CacheReadTokens, r.InputTokens)
		} else {
			unpricedMap[r.Model] = true
		}
	}

	unpriced := make([]string, 0, len(unpricedMap))
	for m := range unpricedMap {
		unpriced = append(unpriced, m)
	}
	sort.Strings(unpriced)

	return AGUsageWindowSummary{
		UncachedInputTokens:       uncached,
		CacheReadTokens:           cacheRead,
		OutputTokens:              output,
		ThinkingTokens:            thinking,
		RequestCount:              len(records),
		EstimatedCostUSD:          costUSD,
		CacheSavingsUSD:           savingsUSD,
		UnpricedModels:            unpriced,
		GeminiCostUSD:             geminiCostUSD,
		GeminiUncachedInputTokens: geminiUncached,
	}
}

func summarizeAGByModel(records []AGTranscriptRecord) []AGModelUsageSummary {
	return summarizeAGByModelWithTopology(records, nil)
}

func summarizeAGByModelWithTopology(records []AGTranscriptRecord, topology map[string]AGTopologyNode) []AGModelUsageSummary {
	return summarizeAGByModelWithTopologyAndCatalog(records, topology, DefaultAGCatalogRegistry.Current())
}

func summarizeAGByModelWithTopologyAndCatalog(records []AGTranscriptRecord, topology map[string]AGTopologyNode, cat *AGCompiledCatalog) []AGModelUsageSummary {
	if cat == nil {
		cat = DefaultAGCatalogRegistry.Current()
	}
	type modeBucket struct {
		tokens    int64
		count     int
		convs     map[string]bool
		anyPriced bool
		costUSD   float64
	}
	type acc struct {
		uncached   int64
		cacheRead  int64
		output     int64
		thinking   int64
		count      int
		pricedAny  bool
		costUSD    float64
		savingsUSD float64
		byMode     map[AGCollaborationMode]*modeBucket
	}
	grouped := map[string]*acc{}
	for _, r := range records {
		a := grouped[r.Model]
		if a == nil {
			a = &acc{byMode: map[AGCollaborationMode]*modeBucket{}}
			grouped[r.Model] = a
		}
		a.uncached += r.InputTokens
		a.cacheRead += r.CacheReadTokens
		a.output += r.OutputTokens
		if r.ThinkingTokens > 0 {
			a.thinking += r.ThinkingTokens
		}
		a.count++

		mode := AGCollabSolo
		if node, ok := topology[r.ConversationID]; ok && node.Mode.IsValid() {
			mode = node.Mode
		}
		mb := a.byMode[mode]
		if mb == nil {
			mb = &modeBucket{convs: map[string]bool{}}
			a.byMode[mode] = mb
		}
		mb.tokens += r.TotalTokens()
		mb.count++
		if r.ConversationID != "" {
			mb.convs[r.ConversationID] = true
		}

		if p := cat.PriceForAt(r.Model, r.Timestamp); p != nil {
			a.pricedAny = true
			recCost := p.CostUSD(r.InputTokens, r.CacheReadTokens, r.OutputTokens)
			a.costUSD += recCost
			a.savingsUSD += p.CacheSavingsUSD(r.CacheReadTokens, r.InputTokens)
			mb.anyPriced = true
			mb.costUSD += recCost
		}
	}

	out := make([]AGModelUsageSummary, 0, len(grouped))
	for model, a := range grouped {
		var costPtr, savingsPtr *float64
		if a.pricedAny {
			c := a.costUSD
			s := a.savingsUSD
			costPtr = &c
			savingsPtr = &s
		}

		useCostWeight := a.pricedAny && a.costUSD > 0
		totalWeight := float64(max(int64(1), a.uncached+a.cacheRead+a.output))
		if useCostWeight {
			totalWeight = a.costUSD
		}

		breakdown := make([]AGModelSourceShare, 0, len(a.byMode))
		for mode, mb := range a.byMode {
			w := float64(mb.tokens)
			if useCostWeight {
				w = mb.costUSD
			}
			share := math.Max(0.0, math.Min(1.0, w/math.Max(1e-9, totalWeight)))
			var mbCostPtr *float64
			if mb.anyPriced {
				v := mb.costUSD
				mbCostPtr = &v
			}
			breakdown = append(breakdown, AGModelSourceShare{
				Mode:              mode,
				Share:             share,
				Tokens:            mb.tokens,
				RequestCount:      mb.count,
				ConversationCount: len(mb.convs),
				CostUSD:           mbCostPtr,
			})
		}
		sort.Slice(breakdown, func(i, j int) bool {
			if math.Abs(breakdown[i].Share-breakdown[j].Share) > 1e-6 {
				return breakdown[i].Share > breakdown[j].Share
			}
			if breakdown[i].Tokens != breakdown[j].Tokens {
				return breakdown[i].Tokens > breakdown[j].Tokens
			}
			return string(breakdown[i].Mode) < string(breakdown[j].Mode)
		})

		out = append(out, AGModelUsageSummary{
			Model:               model,
			DisplayName:         AGModelDisplayName(model),
			UncachedInputTokens: a.uncached,
			CacheReadTokens:     a.cacheRead,
			OutputTokens:        a.output,
			ThinkingTokens:      a.thinking,
			RequestCount:        a.count,
			EstimatedCostUSD:    costPtr,
			CacheSavingsUSD:     savingsPtr,
			SourceBreakdown:     breakdown,
		})
	}

	sortAGModelSummaries(out)
	return out
}

// BuildAGSessionActivities summarizes per-conversation latest model, today spend/turns,
// context size, tool activity, subagent model drift, and routing health.
func BuildAGSessionActivities(
	records []AGTranscriptRecord,
	topology map[string]AGTopologyNode,
	toolActivity map[string]AGConversationToolActivity,
	routingHealth map[string]AGSessionRoutingHealth,
	now time.Time,
) map[string]AGSessionActivitySnapshot {
	return BuildAGSessionActivitiesWithCatalog(records, topology, toolActivity, routingHealth, now, DefaultAGCatalogRegistry.Current())
}

func BuildAGSessionActivitiesWithCatalog(
	records []AGTranscriptRecord,
	topology map[string]AGTopologyNode,
	toolActivity map[string]AGConversationToolActivity,
	routingHealth map[string]AGSessionRoutingHealth,
	now time.Time,
	cat *AGCompiledCatalog,
) map[string]AGSessionActivitySnapshot {
	if cat == nil {
		cat = DefaultAGCatalogRegistry.Current()
	}
	loc := now.Location()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)

	type convAcc struct {
		lastResponseAt      *time.Time
		latestModel         string
		latestContextTokens int64
		todayCostUSD        float64
		todayRequestCount   int
		modelTokens         map[string]int64
	}
	byConv := map[string]*convAcc{}

	for _, r := range records {
		if r.ConversationID == "" || r.Timestamp.After(now) {
			continue
		}
		acc := byConv[r.ConversationID]
		if acc == nil {
			acc = &convAcc{modelTokens: map[string]int64{}}
			byConv[r.ConversationID] = acc
		}
		if acc.lastResponseAt == nil || !r.Timestamp.Before(*acc.lastResponseAt) {
			t := r.Timestamp
			acc.lastResponseAt = &t
			acc.latestContextTokens = r.TotalInputTokens()
			if strings.TrimSpace(r.Model) != "" && !strings.EqualFold(strings.TrimSpace(r.Model), "unknown") {
				acc.latestModel = r.Model
			}
		}
		if !r.Timestamp.Before(todayStart) {
			acc.todayRequestCount++
			if p := cat.PriceForAt(r.Model, r.Timestamp); p != nil {
				acc.todayCostUSD += p.CostUSD(r.InputTokens, r.CacheReadTokens, r.OutputTokens)
			}
		}
		acc.modelTokens[r.Model] += max(int64(1), r.TotalTokens())
	}

	type rootGroup struct {
		childIDs    map[string]bool
		modeTokens  map[AGCollaborationMode]int64
		modelTokens map[string]int64
	}
	childrenByRoot := map[string]*rootGroup{}
	for cid, node := range topology {
		if node.RootConversationID == "" || node.RootConversationID == cid {
			continue
		}
		childAcc, ok := byConv[cid]
		if !ok {
			continue
		}
		grp := childrenByRoot[node.RootConversationID]
		if grp == nil {
			grp = &rootGroup{
				childIDs:    map[string]bool{},
				modeTokens:  map[AGCollaborationMode]int64{},
				modelTokens: map[string]int64{},
			}
			childrenByRoot[node.RootConversationID] = grp
		}
		grp.childIDs[cid] = true
		var childTotal int64
		for m, tk := range childAcc.modelTokens {
			childTotal += tk
			grp.modelTokens[m] += tk
		}
		grp.modeTokens[node.Mode] += max(int64(1), childTotal)
	}

	allIDs := map[string]bool{}
	for cid := range byConv {
		allIDs[cid] = true
	}
	for cid := range toolActivity {
		allIDs[cid] = true
	}
	for cid := range childrenByRoot {
		allIDs[cid] = true
	}

	maxModelByTokens := func(m map[string]int64) string {
		bestM := ""
		var bestT int64 = -1
		for k, v := range m {
			if v > bestT || (v == bestT && k < bestM) {
				bestM = k
				bestT = v
			}
		}
		return bestM
	}

	out := make(map[string]AGSessionActivitySnapshot, len(allIDs))
	for cid := range allIDs {
		acc := byConv[cid]
		tools, hasTools := toolActivity[cid]
		var latestModel string
		var latestCtx int64
		var lastResp *time.Time
		var todayCost float64
		var todayReqs int
		if acc != nil {
			latestModel = acc.latestModel
			latestCtx = acc.latestContextTokens
			lastResp = acc.lastResponseAt
			todayCost = acc.todayCostUSD
			todayReqs = acc.todayRequestCount
		}
		if lastResp == nil && hasTools {
			lastResp = tools.LatestToolAt
		}
		parentPrimary := latestModel
		if parentPrimary == "" && acc != nil {
			parentPrimary = maxModelByTokens(acc.modelTokens)
		}

		var childSummary *AGChildModelDriftSummary
		if grp := childrenByRoot[cid]; grp != nil && len(grp.childIDs) > 0 {
			if topChildModel := maxModelByTokens(grp.modelTokens); topChildModel != "" {
				topMode := AGCollabSubagent
				var bestModeTok int64 = -1
				for md, tk := range grp.modeTokens {
					if tk > bestModeTok || (tk == bestModeTok && string(md) < string(topMode)) {
						topMode = md
						bestModeTok = tk
					}
				}
				hasDrift := false
				if parentPrimary != "" && !strings.EqualFold(strings.TrimSpace(parentPrimary), "unknown") {
					hasDrift = cat.NormalizePricingKey(parentPrimary) != cat.NormalizePricingKey(topChildModel)
				}
				childSummary = &AGChildModelDriftSummary{
					Mode:                         topMode,
					ChildCount:                   len(grp.childIDs),
					ChildPrimaryModel:            topChildModel,
					ChildPrimaryModelDisplayName: AGModelDisplayName(topChildModel),
					HasModelDrift:                hasDrift,
				}
			}
		}

		var rhPtr *AGSessionRoutingHealth
		if rh, ok := routingHealth[cid]; ok {
			cp := rh
			rhPtr = &cp
		}

		latestDisplay := ""
		if latestModel != "" {
			latestDisplay = AGModelDisplayName(latestModel)
		}
		snap := AGSessionActivitySnapshot{
			ConversationID:      cid,
			LatestModel:         latestModel,
			LatestModelDisplay:  latestDisplay,
			LatestContextTokens: latestCtx,
			LastResponseAt:      lastResp,
			TodayCostUSD:        todayCost,
			TodayRequestCount:   todayReqs,
			ChildSummary:        childSummary,
			RoutingHealth:       rhPtr,
		}
		if hasTools {
			snap.LatestToolName = tools.LatestToolName
			snap.LatestToolAt = tools.LatestToolAt
			snap.Recent1hEditCount = tools.Recent1hEditCount
			snap.Recent1hCommandCount = tools.Recent1hCommandCount
			snap.Recent1hReadCount = tools.Recent1hReadCount
		}
		out[cid] = snap
	}
	return out
}

// AGModelDisplayLine is a formatted row for the Antigravity model breakdown list.
type AGModelDisplayLine struct {
	Key     string
	Name    string
	Share   string
	Amount  string
	Priced  bool
	IsOther bool
	Models  []AGModelUsageSummary
}

func sortAGModelSummaries(models []AGModelUsageSummary) {
	sort.Slice(models, func(i, j int) bool {
		pi, pj := models[i].EstimatedCostUSD != nil, models[j].EstimatedCostUSD != nil
		if pi != pj {
			return pi
		}
		if pi && pj && *models[i].EstimatedCostUSD != *models[j].EstimatedCostUSD {
			return *models[i].EstimatedCostUSD > *models[j].EstimatedCostUSD
		}
		ti, tj := models[i].TotalTokens(), models[j].TotalTokens()
		if ti != tj {
			return ti > tj
		}
		return models[i].Model < models[j].Model
	})
}

// BuildAGModelLines sorts models by cost descending, merges models beyond the top 2
// into an "Other" row when > 3 models exist, and allocates shares/amounts via
// largest-remainder rounding so displayed rows sum strictly to 100% and totalCostUSD.
func BuildAGModelLines(models []AGModelUsageSummary, totalCostUSD float64, money MoneyFormat, zh bool) []AGModelDisplayLine {
	if len(models) == 0 {
		return nil
	}
	sorted := make([]AGModelUsageSummary, len(models))
	copy(sorted, models)
	sortAGModelSummaries(sorted)

	type rawGroup struct {
		key     string
		name    string
		isOther bool
		priced  bool
		cost    float64
		tokens  int64
		models  []AGModelUsageSummary
	}

	keep := len(sorted)
	if keep > 3 {
		keep = 2
	}

	groups := make([]rawGroup, 0, 3)
	for i := 0; i < keep; i++ {
		m := sorted[i]
		g := rawGroup{
			key:    m.Model,
			name:   m.DisplayName,
			priced: m.EstimatedCostUSD != nil,
			tokens: m.TotalTokens(),
			models: []AGModelUsageSummary{m},
		}
		if m.EstimatedCostUSD != nil {
			g.cost = *m.EstimatedCostUSD
		}
		groups = append(groups, g)
	}

	if len(sorted) > keep {
		otherName := "Other"
		if zh {
			otherName = "其他"
		}
		g := rawGroup{
			key:     "other",
			name:    otherName,
			isOther: true,
			models:  make([]AGModelUsageSummary, 0, len(sorted)-keep),
		}
		for i := keep; i < len(sorted); i++ {
			m := sorted[i]
			g.models = append(g.models, m)
			g.tokens += m.TotalTokens()
			if m.EstimatedCostUSD != nil {
				g.priced = true
				g.cost += *m.EstimatedCostUSD
			}
		}
		groups = append(groups, g)
	}

	totalPricedCost := 0.0
	var pricedIdx []int
	var pricedCosts []float64
	for i, g := range groups {
		if g.priced {
			totalPricedCost += g.cost
			pricedIdx = append(pricedIdx, i)
			pricedCosts = append(pricedCosts, g.cost)
		}
	}

	shareWeights := make([]float64, len(groups))
	for i, g := range groups {
		if totalPricedCost > 0 {
			if g.priced {
				shareWeights[i] = g.cost
			}
		} else {
			shareWeights[i] = float64(g.tokens)
		}
	}
	shares := FormatShares(shareWeights)

	amounts := make([]string, len(groups))
	if len(pricedIdx) > 0 {
		splitAmounts := money.Split(totalCostUSD, pricedCosts)
		for k, idx := range pricedIdx {
			amounts[idx] = splitAmounts[k]
		}
	}

	out := make([]AGModelDisplayLine, len(groups))
	for i, g := range groups {
		out[i] = AGModelDisplayLine{
			Key:     g.key,
			Name:    g.name,
			Share:   shares[i],
			Amount:  amounts[i],
			Priced:  g.priced,
			IsOther: g.isOther,
			Models:  g.models,
		}
	}
	return out
}

func buildAGDailyTrend(records []AGTranscriptRecord, now time.Time, days int) []AGDailyUsagePoint {
	return buildAGDailyTrendWithCatalog(records, now, days, DefaultAGCatalogRegistry.Current())
}

func buildAGDailyTrendWithCatalog(records []AGTranscriptRecord, now time.Time, days int, cat *AGCompiledCatalog) []AGDailyUsagePoint {
	if cat == nil {
		cat = DefaultAGCatalogRegistry.Current()
	}
	loc := now.Location()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	dayStarts := make([]time.Time, days)
	for i := 0; i < days; i++ {
		dayStarts[i] = todayStart.AddDate(0, 0, -(days-1)+i)
	}
	earliest := dayStarts[0]

	type bucket struct {
		uncached  int64
		cacheRead int64
		output    int64
		requests  int
		cost      float64
	}
	byKey := map[string]*bucket{}
	for _, r := range records {
		if r.Timestamp.Before(earliest) || r.Timestamp.After(now) {
			continue
		}
		key := r.Timestamp.In(loc).Format("2006-01-02")
		b := byKey[key]
		if b == nil {
			b = &bucket{}
			byKey[key] = b
		}
		b.uncached += r.InputTokens
		b.cacheRead += r.CacheReadTokens
		b.output += r.OutputTokens
		b.requests++
		if p := cat.PriceForAt(r.Model, r.Timestamp); p != nil {
			b.cost += p.CostUSD(r.InputTokens, r.CacheReadTokens, r.OutputTokens)
		}
	}

	out := make([]AGDailyUsagePoint, len(dayStarts))
	for i, d := range dayStarts {
		key := d.Format("2006-01-02")
		b := byKey[key]
		if b == nil {
			b = &bucket{}
		}
		out[i] = AGDailyUsagePoint{
			DayKey:              key,
			Date:                d,
			UncachedInputTokens: b.uncached,
			CacheReadTokens:     b.cacheRead,
			OutputTokens:        b.output,
			RequestCount:        b.requests,
			EstimatedCostUSD:    b.cost,
		}
	}
	return out
}
