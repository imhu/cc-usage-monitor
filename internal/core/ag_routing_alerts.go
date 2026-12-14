package core

import (
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	agRoutingAlertRecencyWindowMs  = int64(15) * 60 * 1000
	agRoutingAlertFutureSkewMs     = int64(60) * 1000
	agRoutingAlertDedupTTLSeconds  = 48.0 * 3600.0
	agRoutingAlertFutureClockGrace = 86_400.0
)

type AGRoutingNotificationItem struct {
	DedupKey string
	TitleZh  string
	BodyZh   string
	TitleEn  string
	BodyEn   string
}

func AGRoutingAlertDedupKey(conversationID string, ev AGRoutingEvent) string {
	return fmt.Sprintf("v%d|%s|%s|%d|%s",
		agRoutingRuleVersion,
		conversationID,
		string(ev.Kind),
		ev.AnchorTimestampMs,
		ev.ModelKey,
	)
}

// EvaluateAGRoutingAlerts prunes 48h TTL dedup entries, enforces the enabled watermark &
// 15-minute active recency window, and emits non-duplicate hard-anomaly notifications.
func EvaluateAGRoutingAlerts(
	candidates []AGRoutingAlertCandidate,
	enabled bool,
	watermarkEpochSec float64,
	sentAtByKey map[string]float64,
	now time.Time,
) (items []AGRoutingNotificationItem, updatedSentAt map[string]float64) {
	nowEpoch := float64(now.UnixNano()) / 1e9
	nowMs := int64(math.Round(nowEpoch * 1000.0))
	watermarkMs := int64(math.Round(watermarkEpochSec * 1000.0))

	updatedSentAt = make(map[string]float64, len(sentAtByKey))
	for k, sentAt := range sentAtByKey {
		if math.IsNaN(sentAt) || math.IsInf(sentAt, 0) {
			continue
		}
		age := nowEpoch - sentAt
		if age >= -agRoutingAlertFutureClockGrace && age <= agRoutingAlertDedupTTLSeconds {
			updatedSentAt[k] = sentAt
		}
	}

	if !enabled || len(candidates) == 0 {
		return nil, updatedSentAt
	}

	for _, cand := range candidates {
		ev := cand.Event
		if ev.Severity != AGRoutingSeverityHard {
			continue
		}
		if watermarkEpochSec > 0 && ev.AnchorTimestampMs < watermarkMs {
			continue
		}
		ageMs := nowMs - ev.AnchorTimestampMs
		if ageMs < -agRoutingAlertFutureSkewMs || ageMs > agRoutingAlertRecencyWindowMs {
			continue
		}
		key := AGRoutingAlertDedupKey(cand.ConversationID, ev)
		if _, already := updatedSentAt[key]; already {
			continue
		}
		updatedSentAt[key] = nowEpoch

		shortTitle := strings.TrimSpace(cand.Title)
		if shortTitle == "" {
			if len(cand.ConversationID) > 8 {
				shortTitle = cand.ConversationID[:8]
			} else {
				shortTitle = cand.ConversationID
			}
		}
		runes := []rune(shortTitle)
		if len(runes) > 32 {
			shortTitle = string(runes[:31]) + "…"
		}

		items = append(items, AGRoutingNotificationItem{
			DedupKey: key,
			TitleZh:  "Antigravity 路由异常",
			BodyZh:   fmt.Sprintf("「%s」%s", shortTitle, ev.SummaryZh),
			TitleEn:  "Antigravity routing anomaly",
			BodyEn:   fmt.Sprintf("%q: %s", shortTitle, ev.SummaryEn),
		})
	}
	return items, updatedSentAt
}
