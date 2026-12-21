package core

import (
	"context"
	"database/sql"
	"encoding/binary"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

const agDefaultMatchLookahead = 8

// AGKnownModelEnums maps Antigravity conversation DB model enum IDs to display names
// (aligned 1:1 with upstream shared/pricing-catalog.json).
var AGKnownModelEnums = map[int]string{
	342:  "GPT-OSS 120B (Medium)",
	1016: "Gemini 3.1 Pro (High)",
	1026: "Claude Opus 4.6 (Thinking)",
	1035: "Claude Sonnet 4.6 (Thinking)",
	1071: "Gemini 3.6 Flash (High)",
	1132: "Gemini 3.5 Flash (High)",
	1298: "Gemini 3.7 Flash",
	1318: "Gemini 3.8 Flash",
	1319: "Gemini 3.8 Flash (Medium)",
	1320: "Gemini 3.8 Flash",
	1401: "Claude Opus 5.5 (Medium)",
	1402: "Claude Opus 5.5 (High)",
	1417: "Gemini 4 Argon (High)",
	1418: "Gemini 4 Argon (Medium)",
	1419: "Gemini 4 Argon (Low)",
	1427: "Gemini 4 Carbon (High)",
	1437: "Gemini 4 Carbon (Medium)",
	1525: "Gemini 4 Hydrogen (High)",
	1526: "Gemini 4 Hydrogen (Medium)",
	1528: "Gemini 4 Hydrogen (XHigh)",
	1530: "Gemini 4 Hydrogen (High)",
	1531: "Gemini 4 Hydrogen (XHigh)",
	1532: "Gemini 4 Neon (High)",
	1533: "Gemini 4 Neon (Medium)",
	1535: "Gemini 4 Neon (XHigh)",
	1537: "Orchestrator (Neon)",
	1559: "Gemini Helium (XHigh)",
	1667: "Orchestrator (Carbon)",
	1668: "Orchestrator (Argon)",
	1669: "Gemini 4 Hydrogen (Orchestrator)",
}

type AGThinkingAccountingState string

const (
	AGThinkingPositive     AGThinkingAccountingState = "positive"
	AGThinkingExplicitZero AGThinkingAccountingState = "explicit_zero"
	AGThinkingUnknown      AGThinkingAccountingState = "unknown"
)

type AGTelemetryMatchConfidence string

const (
	AGTelemetryExactUnique AGTelemetryMatchConfidence = "exact_unique"
	AGTelemetryAmbiguous   AGTelemetryMatchConfidence = "ambiguous"
	AGTelemetryUnmatched   AGTelemetryMatchConfidence = "unmatched"
)

type AGTurnEvidenceKey struct {
	TimestampMs     int64
	InputTokens     int64
	CacheReadTokens int64
	OutputTokens    int64
}

func NewAGTurnEvidenceKey(rec AGTranscriptRecord) AGTurnEvidenceKey {
	ms := int64(math.Round(float64(rec.Timestamp.UnixNano()) / 1e6))
	return AGTurnEvidenceKey{
		TimestampMs:     ms,
		InputTokens:     max(int64(0), rec.InputTokens),
		CacheReadTokens: max(int64(0), rec.CacheReadTokens),
		OutputTokens:    max(int64(0), rec.OutputTokens),
	}
}

type AGTurnTelemetryEvidence struct {
	DBRowIdx           *int
	MatchConfidence    AGTelemetryMatchConfidence
	NominalModel       string
	ThinkingState      AGThinkingAccountingState
	ThinkingTokens     *int64
	ChatModelEnum      int
	UsageModelEnum     int
	ExecutionModelEnum int
	RawModelID         string
	DisplayModelName   string
}

var agKnownModelEnumValues = func() map[string]bool {
	m := make(map[string]bool, len(AGKnownModelEnums))
	for _, v := range AGKnownModelEnums {
		m[v] = true
	}
	return m
}()

// AGConversationGenMetadataRow holds bounded numeric telemetry & model metadata decoded from
// `gen_metadata` in conversations/<id>.db. Never exposes prompt/reply text.
type AGConversationGenMetadataRow struct {
	RowIdx             int
	HasRowIdx          bool
	InputTokens        int64
	CacheReadTokens    int64
	OutputTokens       int64
	ThinkingTokens     int64 // 0 when absent/invalid
	HasThinking        bool
	ThinkingState      AGThinkingAccountingState
	TTFTMs             int64
	HasTTFT            bool
	StreamingMs        int64
	HasStreaming       bool
	ModelEnum          int
	UsageModelEnum     int
	ModelName          string
	RawModelID         string
	DisplayModelName   string
	ExecutionModelEnum int
}

// NewAGConversationGenMetadataRow constructs a bounds-validated gen_metadata row.
func NewAGConversationGenMetadataRow(input, cacheRead, output int64, thinking *int64, ttftMs, streamingMs *int64, modelEnum int, modelName string, execEnum int) AGConversationGenMetadataRow {
	return newAGConversationGenMetadataRowFull(0, false, input, cacheRead, output, thinking, nil, ttftMs, streamingMs, modelEnum, 0, modelName, "", modelName, execEnum)
}

func newAGConversationGenMetadataRowFull(rowIdx int, hasRowIdx bool, input, cacheRead, output int64, rawThinking, rawReply *int64, ttftMs, streamingMs *int64, modelEnum, usageEnum int, modelName, rawModelID, displayModelName string, execEnum int) AGConversationGenMetadataRow {
	row := AGConversationGenMetadataRow{
		RowIdx:             rowIdx,
		HasRowIdx:          hasRowIdx,
		InputTokens:        max(int64(0), input),
		CacheReadTokens:    max(int64(0), cacheRead),
		OutputTokens:       max(int64(0), output),
		ThinkingState:      AGThinkingUnknown,
		ModelEnum:          modelEnum,
		UsageModelEnum:     usageEnum,
		ModelName:          strings.TrimSpace(modelName),
		RawModelID:         strings.TrimSpace(rawModelID),
		DisplayModelName:   strings.TrimSpace(displayModelName),
		ExecutionModelEnum: execEnum,
	}
	if row.ModelName == "" {
		if row.DisplayModelName != "" {
			row.ModelName = row.DisplayModelName
		} else {
			row.ModelName = row.RawModelID
		}
	}
	if rawThinking != nil {
		if *rawThinking > 0 && *rawThinking <= row.OutputTokens {
			row.ThinkingTokens = *rawThinking
			row.HasThinking = true
			row.ThinkingState = AGThinkingPositive
		} else if *rawThinking == 0 && row.OutputTokens > 0 {
			row.ThinkingState = AGThinkingExplicitZero
		}
	} else if row.OutputTokens > 0 && rawReply != nil && *rawReply == row.OutputTokens {
		row.ThinkingState = AGThinkingExplicitZero
	}
	if ttftMs != nil && *ttftMs >= 0 && *ttftMs <= AGMaxTelemetryDurationMs {
		row.TTFTMs = *ttftMs
		row.HasTTFT = true
	}
	if streamingMs != nil && *streamingMs > 0 && *streamingMs <= AGMaxTelemetryDurationMs {
		row.StreamingMs = *streamingMs
		row.HasStreaming = true
	}
	return row
}

type agWireField struct {
	wireType uint8
	varint   uint64
	bytesVal []byte
}

func agDecodeWireFields(data []byte, depth int, wanted map[int]bool) (map[int][]agWireField, bool) {
	if depth > 6 {
		return nil, false
	}
	res := map[int][]agWireField{}
	pos := 0
	for pos < len(data) {
		key, n := binary.Uvarint(data[pos:])
		if n <= 0 || n > 10 {
			return nil, false
		}
		pos += n
		fieldNum := int(key >> 3)
		wireType := uint8(key & 0x7)
		if fieldNum <= 0 {
			return nil, false
		}
		keep := wanted == nil || wanted[fieldNum]
		switch wireType {
		case 0:
			v, vn := binary.Uvarint(data[pos:])
			if vn <= 0 || vn > 10 {
				return nil, false
			}
			pos += vn
			if keep {
				res[fieldNum] = append(res[fieldNum], agWireField{wireType: 0, varint: v})
			}
		case 1:
			if pos+8 > len(data) {
				return nil, false
			}
			pos += 8
		case 2:
			rawLen, ln := binary.Uvarint(data[pos:])
			if ln <= 0 || ln > 10 || rawLen > uint64(len(data)-pos-ln) {
				return nil, false
			}
			pos += ln
			end := pos + int(rawLen)
			if keep {
				res[fieldNum] = append(res[fieldNum], agWireField{wireType: 2, bytesVal: data[pos:end]})
			}
			pos = end
		case 5:
			if pos+4 > len(data) {
				return nil, false
			}
			pos += 4
		default:
			return nil, false
		}
	}
	return res, true
}

func agFirstBytesSlice(data []byte, targetField int) ([]byte, bool) {
	pos := 0
	for pos < len(data) {
		key, n := binary.Uvarint(data[pos:])
		if n <= 0 || n > 10 {
			return nil, false
		}
		pos += n
		fieldNum := int(key >> 3)
		wireType := uint8(key & 0x7)
		if fieldNum <= 0 {
			return nil, false
		}
		switch wireType {
		case 0:
			_, vn := binary.Uvarint(data[pos:])
			if vn <= 0 || vn > 10 {
				return nil, false
			}
			pos += vn
		case 1:
			if pos+8 > len(data) {
				return nil, false
			}
			pos += 8
		case 2:
			rawLen, ln := binary.Uvarint(data[pos:])
			if ln <= 0 || ln > 10 || rawLen > uint64(len(data)-pos-ln) {
				return nil, false
			}
			pos += ln
			end := pos + int(rawLen)
			if fieldNum == targetField {
				return data[pos:end], true
			}
			pos = end
		case 5:
			if pos+4 > len(data) {
				return nil, false
			}
			pos += 4
		default:
			return nil, false
		}
	}
	return nil, false
}

func agFirstInt64Field(fields map[int][]agWireField, num int) (int64, bool) {
	list := fields[num]
	if len(list) == 0 || list[0].wireType != 0 {
		return 0, false
	}
	return int64(list[0].varint), true
}

func agFirstBytesField(fields map[int][]agWireField, num int) ([]byte, bool) {
	list := fields[num]
	if len(list) == 0 || list[0].wireType != 2 {
		return nil, false
	}
	return list[0].bytesVal, true
}

func agFirstStringField(fields map[int][]agWireField, num int) string {
	b, ok := agFirstBytesField(fields, num)
	if !ok || len(b) == 0 || !utf8.Valid(b) {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func agDecodeDurationMs(b []byte, depth int) *int64 {
	if len(b) == 0 {
		return nil
	}
	fields, ok := agDecodeWireFields(b, depth+1, nil)
	if !ok {
		return nil
	}
	sec, _ := agFirstInt64Field(fields, 1)
	nanos, _ := agFirstInt64Field(fields, 2)
	if sec < 0 || nanos < 0 || nanos >= 1_000_000_000 {
		return nil
	}
	total := float64(sec)*1000.0 + float64(nanos)/1_000_000.0
	if math.IsNaN(total) || math.IsInf(total, 0) || total < 0 || total > float64(AGMaxTelemetryDurationMs) {
		return nil
	}
	v := int64(math.Round(total))
	return &v
}

var (
	agChatWanted     = map[int]bool{3: true, 4: true, 11: true, 12: true, 19: true, 21: true}
	agUsageWanted    = map[int]bool{1: true, 2: true, 3: true, 5: true, 9: true, 10: true}
	agPlanExecWanted = map[int]bool{1: true}
)

// DecodeAGGenMetadataRow decodes one protobuf row from `gen_metadata.data`.
func DecodeAGGenMetadataRow(blob []byte) (AGConversationGenMetadataRow, bool) {
	return decodeAGGenMetadataRowWithIdx(blob, 0, false)
}

func decodeAGGenMetadataRowWithIdx(blob []byte, rowIdx int, hasRowIdx bool) (AGConversationGenMetadataRow, bool) {
	chatSlice, ok := agFirstBytesSlice(blob, 1)
	if !ok {
		return AGConversationGenMetadataRow{}, false
	}
	chat, ok := agDecodeWireFields(chatSlice, 1, agChatWanted)
	if !ok {
		return AGConversationGenMetadataRow{}, false
	}
	usageBytes, ok := agFirstBytesField(chat, 4)
	if !ok {
		return AGConversationGenMetadataRow{}, false
	}
	usage, ok := agDecodeWireFields(usageBytes, 2, agUsageWanted)
	if !ok {
		return AGConversationGenMetadataRow{}, false
	}

	usageModelEnum := 0
	if rawUsageEnum, ok := agFirstInt64Field(usage, 1); ok && rawUsageEnum > 0 && rawUsageEnum <= 1_000_000 {
		usageModelEnum = int(rawUsageEnum)
	}
	inTok, _ := agFirstInt64Field(usage, 2)
	outTok, _ := agFirstInt64Field(usage, 3)
	cacheTok, _ := agFirstInt64Field(usage, 5)
	var thinkingPtr, replyPtr *int64
	if rawK, ok := agFirstInt64Field(usage, 9); ok {
		v := rawK
		thinkingPtr = &v
	}
	if rawR, ok := agFirstInt64Field(usage, 10); ok {
		v := rawR
		replyPtr = &v
	}

	modelEnum := 0
	if rawEnum, ok := agFirstInt64Field(chat, 3); ok && rawEnum > 0 && rawEnum <= 1_000_000 {
		modelEnum = int(rawEnum)
	}
	rawModelID := agFirstStringField(chat, 19)
	displayModelName := agFirstStringField(chat, 21)
	modelName := displayModelName
	if modelName == "" {
		modelName = rawModelID
	}

	var ttftPtr, streamPtr *int64
	if b, ok := agFirstBytesField(chat, 11); ok {
		ttftPtr = agDecodeDurationMs(b, 1)
	}
	if b, ok := agFirstBytesField(chat, 12); ok {
		streamPtr = agDecodeDurationMs(b, 1)
	}

	execEnum := 0
	if pcSlice, ok := agFirstBytesSlice(blob, 3); ok {
		if peSlice, ok := agFirstBytesSlice(pcSlice, 60); ok {
			if pe, ok := agDecodeWireFields(peSlice, 2, agPlanExecWanted); ok {
				if rawExec, ok := agFirstInt64Field(pe, 1); ok && rawExec > 0 && rawExec <= 1_000_000 {
					execEnum = int(rawExec)
				}
			}
		}
	}

	return newAGConversationGenMetadataRowFull(
		rowIdx, hasRowIdx, inTok, cacheTok, outTok,
		thinkingPtr, replyPtr, ttftPtr, streamPtr,
		modelEnum, usageModelEnum, modelName, rawModelID, displayModelName, execEnum,
	), true
}

func isValidAGConversationID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

func agConversationDBSignature(dbPath string) (sig string, walSize int64, regularOK bool) {
	sig, ok := AGDatabaseFileSignature(dbPath)
	if !ok {
		return "missing", 0, false
	}
	if wInfo, wErr := os.Lstat(dbPath + "-wal"); wErr == nil && !wInfo.IsDir() && wInfo.Mode()&os.ModeSymlink == 0 {
		walSize = wInfo.Size()
	}
	return sig, walSize, true
}

func sqliteImmutableReadOnlyURI(dbPath string, hasActiveWAL bool) string {
	slashed := filepath.ToSlash(filepath.Clean(dbPath))
	rawQuery := "mode=ro&_pragma=busy_timeout(150)&_pragma=query_only(ON)"
	if !hasActiveWAL {
		rawQuery = "mode=ro&immutable=1&_pragma=query_only(ON)"
	}
	u := url.URL{
		Scheme:   "file",
		Path:     slashed,
		RawQuery: rawQuery,
	}
	if len(u.Path) >= 2 && u.Path[1] == ':' {
		u.Path = "/" + u.Path
	}
	return u.String()
}

// ReadAGConversationGenMetadata strictly read-only reads `gen_metadata` from `dbPath`.
// Rejects symlinks cleanly. Uses `immutable=1` only when no non-empty `-wal` is active.
func ReadAGConversationGenMetadata(dbPath string) (rows []AGConversationGenMetadataRow, sig string, transientErr bool) {
	rows, _, sig, transientErr = ReadAGConversationGenMetadataWithParent(dbPath, "")
	return rows, sig, transientErr
}

// DecodeAGDerivedParentCascadeID decodes the parent cascade UUID from `parent_references.data`
// protobuf field 6, enforcing strict canonical 36-character UUID syntax.
func DecodeAGDerivedParentCascadeID(blob []byte) string {
	if len(blob) == 0 {
		return ""
	}
	fields, ok := agDecodeWireFields(blob, 1, map[int]bool{6: true})
	if !ok {
		return ""
	}
	raw := agFirstStringField(fields, 6)
	if !isValidCanonicalUUID(raw) {
		return ""
	}
	return raw
}

func isValidCanonicalUUID(value string) bool {
	if len(value) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		b := value[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if b != '-' {
				return false
			}
			continue
		}
		isHex := (b >= '0' && b <= '9') || (b >= 'A' && b <= 'F') || (b >= 'a' && b <= 'f')
		if !isHex {
			return false
		}
	}
	return true
}

func readAGDerivedParentID(ctx context.Context, db *sql.DB, conversationID string) string {
	var trajectoryType int64
	if err := db.QueryRowContext(ctx, "SELECT trajectory_type FROM trajectory_meta LIMIT 1;").Scan(&trajectoryType); err != nil {
		return ""
	}
	if trajectoryType != 22 {
		return ""
	}
	var blob []byte
	if err := db.QueryRowContext(ctx, "SELECT data FROM parent_references ORDER BY idx ASC LIMIT 1;").Scan(&blob); err != nil || len(blob) == 0 {
		return ""
	}
	parentID := DecodeAGDerivedParentCascadeID(blob)
	if parentID == "" || strings.EqualFold(parentID, conversationID) {
		return ""
	}
	return parentID
}

// ReadAGConversationGenMetadataWithParent reads `gen_metadata` and, for `trajectory_type = 22`
// derived trajectories, extracts the parent cascade UUID from `parent_references`.
func ReadAGConversationGenMetadataWithParent(dbPath, conversationID string) (rows []AGConversationGenMetadataRow, derivedParentID string, sig string, transientErr bool) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, "", "missing", false
	}
	sig, walSize, ok := agConversationDBSignature(dbPath)
	if !ok {
		return nil, "", "missing", false
	}

	db, err := sql.Open("sqlite", sqliteImmutableReadOnlyURI(dbPath, walSize > 0))
	if err != nil {
		return nil, "", sig, true
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	qRows, err := db.QueryContext(ctx, "SELECT idx, data FROM gen_metadata ORDER BY idx ASC;")
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "no such table") || strings.Contains(msg, "no such column") {
			return nil, "", sig, false
		}
		return nil, "", sig, true
	}
	defer qRows.Close()

	for qRows.Next() {
		var rowIdx int
		var blob []byte
		if err := qRows.Scan(&rowIdx, &blob); err != nil {
			continue
		}
		if len(blob) > 0 {
			if decoded, ok := decodeAGGenMetadataRowWithIdx(blob, rowIdx, true); ok {
				rows = append(rows, decoded)
			}
		}
	}
	if err := qRows.Err(); err != nil {
		return nil, "", sig, true
	}
	if conversationID != "" {
		derivedParentID = readAGDerivedParentID(ctx, db, conversationID)
	}
	return rows, derivedParentID, sig, false
}

// AGModelPriorityLevel classifies Antigravity model strings for monotonic upgrade & enrichment:
// 1 = empty / unknown, 2 = Orchestrator family, 3 = concrete named model.
func AGModelPriorityLevel(rawModel string) int {
	trimmed := strings.ToLower(strings.TrimSpace(rawModel))
	if trimmed == "" || trimmed == "unknown" {
		return 1
	}
	if trimmed == "orchestrator" ||
		strings.HasPrefix(trimmed, "orchestrator ") ||
		strings.HasPrefix(trimmed, "orchestrator(") ||
		strings.HasPrefix(trimmed, "orchestrator-") ||
		strings.HasPrefix(trimmed, "orchestrator_") {
		return 2
	}
	return 3
}

// IsTrustedAGModelNameCandidate guards DB `chat.modelName` against schema drift or prompt text leakage.
func IsTrustedAGModelNameCandidate(raw string, at time.Time) bool {
	return IsTrustedAGModelNameCandidateWithCatalog(raw, at, DefaultAGCatalogRegistry.Current())
}

func IsTrustedAGModelNameCandidateWithCatalog(raw string, at time.Time, cat *AGCompiledCatalog) bool {
	if cat == nil {
		cat = DefaultAGCatalogRegistry.Current()
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 64 {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		ok := (c >= '0' && c <= '9') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			c == ' ' || c == '.' || c == '(' || c == ')' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	if AGModelPriorityLevel(trimmed) != 3 {
		return false
	}
	if cat.ModelEnumValues[trimmed] {
		return true
	}
	id := cat.ParseStrictModelIdentity(trimmed)
	if id.Family == "unknown" || id.IsOrchestratorWrapper {
		return false
	}
	return cat.PriceForAt(trimmed, at) != nil
}

// ResolveAGEnrichedModel upgrades Level <= 2 (Orchestrator family / unknown) models using
// gen_metadata while protecting already-priced originals from unpriced candidates.
func ResolveAGEnrichedModel(transcriptModel string, at time.Time, row AGConversationGenMetadataRow) string {
	return ResolveAGEnrichedModelWithCatalog(transcriptModel, at, row, DefaultAGCatalogRegistry.Current())
}

func ResolveAGEnrichedModelWithCatalog(transcriptModel string, at time.Time, row AGConversationGenMetadataRow, cat *AGCompiledCatalog) string {
	if cat == nil {
		cat = DefaultAGCatalogRegistry.Current()
	}
	if AGModelPriorityLevel(transcriptModel) > 2 {
		return transcriptModel
	}
	candidate := ""
	if row.ModelName != "" && IsTrustedAGModelNameCandidateWithCatalog(row.ModelName, at, cat) {
		candidate = row.ModelName
	} else if mapped, ok := cat.ModelEnums[row.UsageModelEnum]; ok && AGModelPriorityLevel(mapped) == 3 {
		candidate = mapped
	} else if mapped, ok := cat.ModelEnums[row.ModelEnum]; ok && AGModelPriorityLevel(mapped) == 3 {
		candidate = mapped
	} else if row.ExecutionModelEnum > 0 && row.ModelEnum == row.ExecutionModelEnum {
		if mapped, ok := cat.ModelEnums[row.ExecutionModelEnum]; ok && AGModelPriorityLevel(mapped) == 3 {
			candidate = mapped
		}
	}
	if candidate == "" {
		return transcriptModel
	}
	if cat.PriceForAt(transcriptModel, at) != nil && cat.PriceForAt(candidate, at) == nil {
		return transcriptModel
	}
	return candidate
}

// EnrichAGTranscriptRecords enriches transcript records with `gen_metadata` rows using strict
// ordered finite-lookahead `(InputTokens, CacheReadTokens, OutputTokens)` triplet equality.
func EnrichAGTranscriptRecords(records []AGTranscriptRecord, genRows []AGConversationGenMetadataRow, lookahead int, resolveModels bool) ([]AGTranscriptRecord, int) {
	out, matched, _ := EnrichAGTranscriptRecordsWithEvidence(records, nil, genRows, lookahead, resolveModels)
	return out, matched
}

// EnrichAGTranscriptRecordsWithEvidence enriches transcript records and returns per-turn DB telemetry
// evidence including exact_unique vs ambiguous match confidence for routing anomaly detection.
func EnrichAGTranscriptRecordsWithEvidence(
	records []AGTranscriptRecord,
	nominalModels []string,
	genRows []AGConversationGenMetadataRow,
	lookahead int,
	resolveModels bool,
) ([]AGTranscriptRecord, int, map[AGTurnEvidenceKey]AGTurnTelemetryEvidence) {
	return EnrichAGTranscriptRecordsWithEvidenceAndCatalog(records, nominalModels, genRows, lookahead, resolveModels, DefaultAGCatalogRegistry.Current())
}

func EnrichAGTranscriptRecordsWithEvidenceAndCatalog(
	records []AGTranscriptRecord,
	nominalModels []string,
	genRows []AGConversationGenMetadataRow,
	lookahead int,
	resolveModels bool,
	cat *AGCompiledCatalog,
) ([]AGTranscriptRecord, int, map[AGTurnEvidenceKey]AGTurnTelemetryEvidence) {
	if cat == nil {
		cat = DefaultAGCatalogRegistry.Current()
	}
	if len(records) == 0 || len(genRows) == 0 {
		return records, 0, nil
	}
	if lookahead <= 0 {
		lookahead = agDefaultMatchLookahead
	}
	out := make([]AGTranscriptRecord, len(records))
	copy(out, records)
	evidence := make(map[AGTurnEvidenceKey]AGTurnTelemetryEvidence)

	genCursor := 0
	matched := 0
	for i := range out {
		rec := out[i]
		upper := min(len(genRows), genCursor+lookahead)
		found := -1
		tripletMatches := 0
		for j := genCursor; j < upper; j++ {
			g := genRows[j]
			if g.InputTokens == rec.InputTokens &&
				g.CacheReadTokens == rec.CacheReadTokens &&
				g.OutputTokens == rec.OutputTokens {
				if found < 0 {
					found = j
				}
				tripletMatches++
			}
		}
		if found < 0 {
			continue
		}
		g := genRows[found]
		genCursor = found + 1
		matched++

		dupRec := false
		rLow := max(0, i-lookahead+1)
		rHigh := min(len(records), i+lookahead)
		for r := rLow; r < rHigh; r++ {
			if r == i {
				continue
			}
			other := records[r]
			if other.InputTokens == rec.InputTokens &&
				other.CacheReadTokens == rec.CacheReadTokens &&
				other.OutputTokens == rec.OutputTokens {
				dupRec = true
				break
			}
		}

		conf := AGTelemetryAmbiguous
		if tripletMatches == 1 && !dupRec {
			conf = AGTelemetryExactUnique
		}
		nom := rec.Model
		if i < len(nominalModels) && strings.TrimSpace(nominalModels[i]) != "" {
			nom = nominalModels[i]
		}
		var idxPtr *int
		if g.HasRowIdx {
			v := g.RowIdx
			idxPtr = &v
		}
		var thinkPtr *int64
		if g.HasThinking {
			v := g.ThinkingTokens
			thinkPtr = &v
		}
		evidence[NewAGTurnEvidenceKey(rec)] = AGTurnTelemetryEvidence{
			DBRowIdx:           idxPtr,
			MatchConfidence:    conf,
			NominalModel:       nom,
			ThinkingState:      g.ThinkingState,
			ThinkingTokens:     thinkPtr,
			ChatModelEnum:      g.ModelEnum,
			UsageModelEnum:     g.UsageModelEnum,
			ExecutionModelEnum: g.ExecutionModelEnum,
			RawModelID:         g.RawModelID,
			DisplayModelName:   g.DisplayModelName,
		}

		if resolveModels {
			baseModel := nom
			resolved := ResolveAGEnrichedModelWithCatalog(baseModel, rec.Timestamp, g, cat)
			if resolved == baseModel && rec.Model != baseModel {
				if cat.PriceForAt(rec.Model, rec.Timestamp) != nil && cat.PriceForAt(baseModel, rec.Timestamp) == nil {
					resolved = rec.Model
				}
			}
			out[i].Model = resolved
		}
		if g.HasThinking {
			out[i].ThinkingTokens = g.ThinkingTokens
		}
		if g.HasTTFT {
			out[i].HasTTFT = true
			out[i].TTFTMs = g.TTFTMs
		}
		if g.HasStreaming {
			out[i].StreamingMs = g.StreamingMs
		}
	}
	return out, matched, evidence
}
