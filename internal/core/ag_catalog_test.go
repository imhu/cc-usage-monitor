package core

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestAGEmbeddedCatalogParityAndHelium(t *testing.T) {
	DefaultAGCatalogRegistry.ResetToEmbedded()
	cat := DefaultAGCatalogRegistry.Current()
	if cat.Revision < 2 {
		t.Fatalf("expected embedded catalog revision >= 2, got %d", cat.Revision)
	}
	if cat.ModelEnums[1559] != "Gemini Helium (XHigh)" {
		t.Fatalf("expected enum 1559 = Gemini Helium (XHigh), got %q", cat.ModelEnums[1559])
	}
	for _, m := range []string{"Gemini Helium (XHigh)", "gemini-helium-xhigh", "gemini-4-helium", "Orchestrator (Helium)"} {
		p := AGPriceForAt(m, time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC))
		if p == nil || p.InputPerMillion != 1.5 || p.CacheReadPerMillion != 0.075 || p.OutputPerMillion != 7.5 {
			t.Fatalf("unexpected Helium price for %q: %+v", m, p)
		}
		if !IsGeminiQuotaFamily(m) || !IsAGGemini4Model(m) {
			t.Fatalf("expected %q to be Gemini 4 quota family", m)
		}
	}
	for _, m := range []string{"Gemini Neon (XHigh)", "Gemini Carbon (High)", "Gemini Hydrogen (High)", "Gemini Helium (XHigh)"} {
		id := ParseStrictAGModelIdentity(m)
		if id.Family == "unknown" {
			t.Fatalf("expected no-4 name %q to parse strictly, got unknown", m)
		}
	}
}

func TestAGCatalogCompileValidationFailClosed(t *testing.T) {
	if _, err := CompileAGCatalog([]byte("{bad json"), 1); err == nil {
		t.Fatal("expected error on invalid JSON")
	}
	if _, err := CompileAGCatalog(make([]byte, AGMaxCatalogPayloadBytes+1), 1); err == nil {
		t.Fatal("expected error on oversized payload")
	}

	var doc map[string]any
	if err := json.Unmarshal(agEmbeddedPricingCatalogJSON, &doc); err != nil {
		t.Fatal(err)
	}
	// Negative rate rejected
	rules := doc["rules"].([]any)
	firstRule := rules[0].(map[string]any)
	price := firstRule["price"].(map[string]any)
	origInput := price["inputPerMillion"]
	price["inputPerMillion"] = -1.0
	badRate, _ := json.Marshal(doc)
	if _, err := CompileAGCatalog(badRate, 2); err == nil {
		t.Fatal("expected negative rate rejected")
	}
	// Parity mismatch rejected
	price["inputPerMillion"] = 99.0
	badParity, _ := json.Marshal(doc)
	if _, err := CompileAGCatalog(badParity, 2); err == nil {
		t.Fatal("expected parity mismatch rejected")
	}
	price["inputPerMillion"] = origInput

	// Same-revision conflict rejected by registry
	reg, err := NewAGCatalogRegistry(agEmbeddedPricingCatalogJSON)
	if err != nil {
		t.Fatal(err)
	}
	doc["gemini4Keywords"] = append(doc["gemini4Keywords"].([]any), "krypton")
	conflictRaw, _ := json.Marshal(doc)
	if act, _, err := reg.ActivateIfNewer(conflictRaw); err == nil || act {
		t.Fatalf("expected same-revision conflict rejected, act=%v err=%v", act, err)
	}
}

func TestAGCatalogUpdaterLifecycleAndSecurity(t *testing.T) {
	if !IsTrustedAGCatalogURL(DefaultAGCatalogSourceURL) {
		t.Fatal("default catalog URL must be trusted")
	}
	for _, bad := range []string{
		"http://raw.githubusercontent.com/a/b.json",
		"https://evil.example.com/pricing-catalog.json",
		"https://user:pass@raw.githubusercontent.com/a/b.json",
		"https://raw.githubusercontent.com:8443/a/b.json",
	} {
		if IsTrustedAGCatalogURL(bad) {
			t.Fatalf("expected untrusted URL rejected: %s", bad)
		}
	}

	var doc map[string]any
	if err := json.Unmarshal(agEmbeddedPricingCatalogJSON, &doc); err != nil {
		t.Fatal(err)
	}
	doc["revision"] = int(doc["revision"].(float64)) + 1
	enums := doc["modelEnums"].(map[string]any)
	enums["1999"] = "Gemini Helium (Medium)"
	vNextRaw, _ := json.Marshal(doc)

	tmp := t.TempDir()
	cachePath := filepath.Join(tmp, "usage-monitor-pricing-catalog-v1.json")
	reg, err := NewAGCatalogRegistry(agEmbeddedPricingCatalogJSON)
	if err != nil {
		t.Fatal(err)
	}

	calls := 0
	var lastETag string
	mode := "200"
	transport := func(ctx context.Context, urlStr, etag string, timeout time.Duration) (int, []byte, string, error) {
		calls++
		lastETag = etag
		switch mode {
		case "200":
			return http.StatusOK, vNextRaw, `"etag-v3"`, nil
		case "304":
			return http.StatusNotModified, nil, `"etag-v3"`, nil
		default:
			return 0, nil, "", errors.New("network down")
		}
	}

	u := NewAGPricingCatalogUpdater(AGCatalogUpdaterOptions{
		CachePath:       cachePath,
		Registry:        reg,
		RefreshInterval: 12 * time.Hour,
		FailureBackoff:  15 * time.Minute,
		Transport:       transport,
	})
	now := time.Date(2026, 12, 21, 3, 0, 0, 0, time.UTC)

	// 1. 200 activates newer catalog & writes cache
	act, err := u.RefreshIfStale(context.Background(), "", now)
	if err != nil || !act || reg.Current().ModelEnums[1999] != "Gemini Helium (Medium)" {
		t.Fatalf("expected vNext activated, act=%v err=%v enum=%q", act, err, reg.Current().ModelEnums[1999])
	}

	// 2. Within 12h TTL -> skipped
	act, err = u.RefreshIfStale(context.Background(), "", now.Add(time.Hour))
	if err != nil || act || calls != 1 {
		t.Fatalf("expected TTL skip, act=%v err=%v calls=%d", act, err, calls)
	}

	// 3. After 12h TTL -> sends If-None-Match & accepts 304
	mode = "304"
	act, err = u.RefreshIfStale(context.Background(), "", now.Add(13*time.Hour))
	if err != nil || act || calls != 2 || lastETag != `"etag-v3"` {
		t.Fatalf("expected 304 with etag, act=%v err=%v calls=%d etag=%q", act, err, calls, lastETag)
	}

	// 4. Failure triggers 15m backoff
	mode = "err"
	if _, err := u.RefreshIfStale(context.Background(), "", now.Add(26*time.Hour)); err == nil {
		t.Fatal("expected error on network failure")
	}
	if _, err := u.RefreshIfStale(context.Background(), "", now.Add(26*time.Hour+5*time.Minute)); err != nil || calls != 3 {
		t.Fatalf("expected failure backoff skip, err=%v calls=%d", err, calls)
	}

	// 5. Fresh registry loads persisted cache synchronously
	reg2, err := NewAGCatalogRegistry(agEmbeddedPricingCatalogJSON)
	if err != nil {
		t.Fatal(err)
	}
	u2 := NewAGPricingCatalogUpdater(AGCatalogUpdaterOptions{CachePath: cachePath, Registry: reg2})
	if !u2.LoadCachedIfNewer(now) || reg2.Current().ModelEnums[1999] != "Gemini Helium (Medium)" {
		t.Fatalf("expected cached catalog loaded into reg2")
	}

	// 6. futureVersion cache stays read-only
	fvPath := filepath.Join(tmp, "future-catalog.json")
	if err := os.WriteFile(fvPath, []byte(`{"version":99,"revision":999}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reg3, _ := NewAGCatalogRegistry(agEmbeddedPricingCatalogJSON)
	u3 := NewAGPricingCatalogUpdater(AGCatalogUpdaterOptions{CachePath: fvPath, Registry: reg3})
	if u3.LoadCachedIfNewer(now) {
		t.Fatal("futureVersion cache must not activate")
	}
}

func TestAGCatalogReEnrichmentPreservesPricedOriginal(t *testing.T) {
	cat := DefaultAGCatalogRegistry.Current()
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	rec := AGTranscriptRecord{
		ConversationID:  "c1",
		Timestamp:       now,
		Model:           "Gemini 4 Neon (High)",
		InputTokens:     100,
		CacheReadTokens: 200,
		OutputTokens:    50,
	}
	row := AGConversationGenMetadataRow{
		InputTokens:      100,
		CacheReadTokens:  200,
		OutputTokens:     50,
		ModelEnum:        1559,
		UsageModelEnum:   1559,
		ModelName:        "Unknown Experimental XYZ",
		DisplayModelName: "Unknown Experimental XYZ",
	}
	out, matched, _ := EnrichAGTranscriptRecordsWithEvidenceAndCatalog([]AGTranscriptRecord{rec}, []string{"Gemini 4 Neon (High)"}, []AGConversationGenMetadataRow{row}, 8, true, cat)
	if matched != 1 || out[0].Model != "Gemini 4 Neon (High)" {
		t.Fatalf("expected priced Level-3 original preserved, matched=%d model=%q", matched, out[0].Model)
	}

	// Orchestrator nominal model upgrades via enum 1559 -> Gemini Helium (XHigh)
	orchRec := rec
	orchRec.Model = "Orchestrator"
	out2, matched2, _ := EnrichAGTranscriptRecordsWithEvidenceAndCatalog([]AGTranscriptRecord{orchRec}, []string{"Orchestrator"}, []AGConversationGenMetadataRow{row}, 8, true, cat)
	if matched2 != 1 || out2[0].Model != "Gemini Helium (XHigh)" {
		t.Fatalf("expected Orchestrator upgraded to Gemini Helium (XHigh), matched=%d model=%q", matched2, out2[0].Model)
	}
}

func TestAGTranscriptIndexReEnrichesUnchangedDBOnCatalogGenerationAdvance(t *testing.T) {
	encodeVarintField := func(fieldNum, val uint64) []byte {
		b := binary.AppendUvarint(nil, (fieldNum<<3)|0)
		return binary.AppendUvarint(b, val)
	}
	encodeBytesField := func(fieldNum uint64, payload []byte) []byte {
		b := binary.AppendUvarint(nil, (fieldNum<<3)|2)
		b = binary.AppendUvarint(b, uint64(len(payload)))
		return append(b, payload...)
	}

	usage := append(encodeVarintField(1, 1999), encodeVarintField(2, 100)...)
	usage = append(usage, encodeVarintField(3, 50)...)
	usage = append(usage, encodeVarintField(5, 200)...)
	chat := append(encodeVarintField(3, 1999), encodeBytesField(4, usage)...)
	genBlob := encodeBytesField(1, chat)

	tmp := t.TempDir()
	brainDir := filepath.Join(tmp, "brain")
	convDir := filepath.Join(tmp, "conversations")
	convID := "conv-cat-upgrade"
	logsDir := filepath.Join(brainDir, convID, ".system_generated", "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	line := `{"created_at":"` + now.Format(time.RFC3339) + `","model":"Orchestrator","input_tokens":100,"cache_read_tokens":200,"output_tokens":50}` + "\n"
	if err := os.WriteFile(filepath.Join(logsDir, "transcript.jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(convDir, convID+".db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE gen_metadata (idx INTEGER, data BLOB);`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO gen_metadata VALUES (0, ?);`, genBlob); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	reg, err := NewAGCatalogRegistry(agEmbeddedPricingCatalogJSON)
	if err != nil {
		t.Fatal(err)
	}
	idx := NewAGTranscriptIndex(brainDir)

	// Under embedded catalog (rev 2), enum 1999 is unknown -> remains Orchestrator.
	out1 := idx.RefreshDetailedWithCatalog(reg.Current())
	if len(out1.Records) != 1 || out1.Records[0].Model != "Orchestrator" {
		t.Fatalf("expected Orchestrator under embedded catalog, got %+v", out1.Records)
	}

	// Activate rev+1 catalog mapping 1999 -> Gemini Helium (Medium) without touching DB or transcript.
	var doc map[string]any
	if err := json.Unmarshal(agEmbeddedPricingCatalogJSON, &doc); err != nil {
		t.Fatal(err)
	}
	doc["revision"] = int(doc["revision"].(float64)) + 1
	enums := doc["modelEnums"].(map[string]any)
	enums["1999"] = "Gemini Helium (Medium)"
	vNextRaw, _ := json.Marshal(doc)
	act, nextCat, err := reg.ActivateIfNewer(vNextRaw)
	if err != nil || !act {
		t.Fatalf("expected vNext activated, act=%v err=%v", act, err)
	}

	out2 := idx.RefreshDetailedWithCatalog(nextCat)
	if len(out2.Records) != 1 || out2.Records[0].Model != "Gemini Helium (Medium)" {
		t.Fatalf("expected unchanged DB re-enriched to Gemini Helium (Medium), got %+v", out2.Records)
	}
}
