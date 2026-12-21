package core

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

const (
	agRoutingAlertRecencyWindowMs  = int64(15) * 60 * 1000
	agRoutingAlertFutureSkewMs     = int64(60) * 1000
	agRoutingAlertDedupTTLSeconds  = 48.0 * 3600.0
	agRoutingAlertFutureClockGrace = 86_400.0
	agRoutingReadTTLSeconds        = 30.0 * 86_400.0
	agRoutingReadMaxEntries        = 300
)

type AGRoutingNotificationItem struct {
	DedupKey string
	TitleZh  string
	BodyZh   string
	TitleEn  string
	BodyEn   string
}

func AGRoutingAlertDedupKey(conversationID string, ev AGRoutingEvent) string {
	return AGRoutingEventKey(conversationID, ev)
}

// PruneAGRoutingReadAt drops invalid/expired (>30d) entries and caps the map at the 300 most recent keys.
func PruneAGRoutingReadAt(readAt map[string]float64, now time.Time) map[string]float64 {
	if len(readAt) == 0 {
		return map[string]float64{}
	}
	nowEpoch := float64(now.UnixNano()) / 1e9
	type entry struct {
		key string
		ts  float64
	}
	kept := make([]entry, 0, len(readAt))
	for k, ts := range readAt {
		if strings.TrimSpace(k) == "" || math.IsNaN(ts) || math.IsInf(ts, 0) {
			continue
		}
		age := nowEpoch - ts
		if age >= -agRoutingAlertFutureClockGrace && age <= agRoutingReadTTLSeconds {
			kept = append(kept, entry{key: k, ts: ts})
		}
	}
	if len(kept) > agRoutingReadMaxEntries {
		sort.Slice(kept, func(i, j int) bool {
			if kept[i].ts != kept[j].ts {
				return kept[i].ts > kept[j].ts
			}
			return kept[i].key < kept[j].key
		})
		kept = kept[:agRoutingReadMaxEntries]
	}
	out := make(map[string]float64, len(kept))
	for _, e := range kept {
		out[e.key] = e.ts
	}
	return out
}

// MarkAGRoutingEventsRead records event keys as read at now, pruning expired entries and enforcing the 300-entry cap.
func MarkAGRoutingEventsRead(existing map[string]float64, keys []string, now time.Time) map[string]float64 {
	nowEpoch := float64(now.UnixNano()) / 1e9
	merged := make(map[string]float64, len(existing)+len(keys))
	for k, ts := range existing {
		merged[k] = ts
	}
	for _, k := range keys {
		trimmed := strings.TrimSpace(k)
		if trimmed != "" {
			merged[trimmed] = nowEpoch
		}
	}
	return PruneAGRoutingReadAt(merged, now)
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
			TitleZh:  "Antigravity 模型异常",
			BodyZh:   fmt.Sprintf("「%s」%s", shortTitle, ev.SummaryZh),
			TitleEn:  "Antigravity model issue",
			BodyEn:   fmt.Sprintf("%q: %s", shortTitle, ev.SummaryEn),
		})
	}
	return items, updatedSentAt
}
