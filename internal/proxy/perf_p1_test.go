package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"antigravity-mobile/internal/inspector"
	"antigravity-mobile/internal/testutil"
)

func TestEnrichRawTrajectoriesEntriesSkipRespBytesMatchesPerID(t *testing.T) {
	testutil.TempHome(t)
	p := NewProxy(inspector.NewInspector(10 * time.Second))
	p.SetTestUpstream(18443, "tok-p1")

	rawEntries := map[string]json.RawMessage{
		"11111111-1111-1111-1111-111111111111": json.RawMessage(`{"summary":"Active Alpha","status":"CASCADE_RUN_STATUS_IDLE","stepCount":4,"lastModifiedTime":"2026-12-14T01:00:00Z"}`),
		"22222222-2222-2222-2222-222222222222": json.RawMessage(`{"summary":"Archived Beta","status":"CASCADE_RUN_STATUS_IDLE","stepCount":2,"lastModifiedTime":"2026-12-14T00:30:00Z","annotations":{"archived":true}}`),
	}
	idx := buildTrajectoriesIndexFromMap(rawEntries)

	respTrue, perIDTrue, activeTrue, archTrue, err := p.enrichRawTrajectoriesEntriesWithResp(
		context.Background(), rawEntries, nil, idx, 18443, "tok-p1", true, false, false, false, "", true, true,
	)
	if err != nil {
		t.Fatalf("enrichRawTrajectoriesEntriesWithResp(true) failed: %v", err)
	}
	if len(respTrue) == 0 {
		t.Fatalf("expected non-empty respBytes when needRespBytes=true")
	}

	respFalse, perIDFalse, activeFalse, archFalse, err := p.enrichRawTrajectoriesEntriesWithResp(
		context.Background(), rawEntries, nil, idx, 18443, "tok-p1", true, false, false, false, "", true, false,
	)
	if err != nil {
		t.Fatalf("enrichRawTrajectoriesEntriesWithResp(false) failed: %v", err)
	}
	if respFalse != nil {
		t.Fatalf("expected nil respBytes when needRespBytes=false, got %d bytes", len(respFalse))
	}
	if archTrue != archFalse {
		t.Fatalf("archivedCount mismatch: true=%d false=%d", archTrue, archFalse)
	}
	if len(perIDTrue) != len(perIDFalse) || len(activeTrue) != len(activeFalse) {
		t.Fatalf("perID/activePerID size mismatch: perID %d vs %d, active %d vs %d", len(perIDTrue), len(perIDFalse), len(activeTrue), len(activeFalse))
	}
	for id, rawTrue := range perIDTrue {
		if !bytes.Equal(rawTrue, perIDFalse[id]) {
			t.Fatalf("perID[%s] mismatch:\ntrue:  %s\nfalse: %s", id, string(rawTrue), string(perIDFalse[id]))
		}
	}
	for id, rawTrue := range activeTrue {
		if !bytes.Equal(rawTrue, activeFalse[id]) {
			t.Fatalf("activePerID[%s] mismatch:\ntrue:  %s\nfalse: %s", id, string(rawTrue), string(activeFalse[id]))
		}
	}
}

func TestReactiveDeltaIdenticalBytesEarlyExitAndIndexReuse(t *testing.T) {
	p := NewProxy(inspector.NewInspector(10 * time.Second))
	port := 19443
	token := "tok-reactive-p1"

	rawA := json.RawMessage(`{"summary":"Session A","status":"CASCADE_RUN_STATUS_IDLE","stepCount":5,"lastModifiedTime":"2026-12-14T01:00:00Z"}`)
	rawB := json.RawMessage(`{"summary":"Session B","status":"CASCADE_RUN_STATUS_RUNNING","stepCount":3,"lastModifiedTime":"2026-12-14T01:01:00Z","trajectoryMetadata":{"parentConversationId":"aaaa-1111","nestingDepth":1}}`)

	if !p.applyReactiveSummaryUpdatesForBackendGen(port, token, backendTypeLocal, map[string]json.RawMessage{
		"aaaa-1111": rawA,
		"bbbb-2222": rawB,
	}, true, 0, false) {
		t.Fatalf("expected initial reactive frame to return true")
	}

	p.allTrajectories.mu.Lock()
	genAfterInit := p.allTrajectories.gen
	prevEntries := cloneRawEntriesMap(p.allTrajectories.entries)
	prevParsed := p.allTrajectories.parsed
	p.allTrajectories.mu.Unlock()

	// 1. Byte-identical non-initial delta (including whitespace padding and non-existent removal)
	// must return false and not bump s.gen.
	if p.applyReactiveSummaryUpdatesForBackendGen(port, token, backendTypeLocal, map[string]json.RawMessage{
		"aaaa-1111": json.RawMessage("  " + string(rawA) + "\n"),
		"non-exist": json.RawMessage(`null`),
	}, false, 0, false) {
		t.Fatalf("expected byte-identical non-initial delta to short-circuit and return false")
	}

	p.allTrajectories.mu.Lock()
	genAfterNoop := p.allTrajectories.gen
	p.allTrajectories.mu.Unlock()
	if genAfterNoop != genAfterInit {
		t.Fatalf("expected s.gen unchanged on no-op delta: before=%d after=%d", genAfterInit, genAfterNoop)
	}

	// 2. Genuine change must return true and bump s.gen.
	rawAChanged := json.RawMessage(`{"summary":"Session A updated","status":"CASCADE_RUN_STATUS_RUNNING","stepCount":6,"lastModifiedTime":"2026-12-14T01:02:00Z"}`)
	if !p.applyReactiveSummaryUpdatesForBackendGen(port, token, backendTypeLocal, map[string]json.RawMessage{
		"aaaa-1111": rawAChanged,
	}, false, 0, false) {
		t.Fatalf("expected changed non-initial delta to return true")
	}
	p.allTrajectories.mu.Lock()
	genAfterChange := p.allTrajectories.gen
	p.allTrajectories.mu.Unlock()
	if genAfterChange <= genAfterInit {
		t.Fatalf("expected s.gen to increment on real delta: before=%d after=%d", genAfterInit, genAfterChange)
	}

	// 3. buildTrajectoriesIndexReusing reuses unchanged entries and accurately reflects modified/added/deleted entries.
	rawC := json.RawMessage(`{"summary":"Session C","status":"CASCADE_RUN_STATUS_IDLE","stepCount":1,"lastModifiedTime":"2026-12-14T01:03:00Z"}`)
	nextSummaries := map[string]json.RawMessage{
		"aaaa-1111": rawAChanged, // modified
		"bbbb-2222": rawB,        // unchanged -> reused
		"cccc-3333": rawC,        // added
	}
	reused := buildTrajectoriesIndexReusing(nextSummaries, prevEntries, prevParsed)
	fresh := buildTrajectoriesIndexFromMap(nextSummaries)

	if len(reused.sortedIDs) != 3 || reused.sigByID["bbbb-2222"] != prevParsed.sigByID["bbbb-2222"] {
		t.Fatalf("expected unchanged bbbb-2222 signature reused, got %d vs %d", reused.sigByID["bbbb-2222"], prevParsed.sigByID["bbbb-2222"])
	}
	if reused.metaByID["aaaa-1111"].StepCount != 6 || reused.metaByID["aaaa-1111"].Status != "CASCADE_RUN_STATUS_RUNNING" {
		t.Fatalf("expected modified aaaa-1111 parsed freshly, got %+v", reused.metaByID["aaaa-1111"])
	}
	if reused.metaByID["cccc-3333"].Summary != "Session C" {
		t.Fatalf("expected added cccc-3333 parsed freshly, got %+v", reused.metaByID["cccc-3333"])
	}
	if kids := reused.childrenByParent["aaaa-1111"]; len(kids) != 1 || kids[0] != "bbbb-2222" {
		t.Fatalf("expected reused child link aaaa-1111 -> bbbb-2222, got %v", kids)
	}
	sigReused, ok1 := reused.computeListSignature()
	sigFresh, ok2 := fresh.computeListSignature()
	if !ok1 || !ok2 || sigReused != sigFresh {
		t.Fatalf("reused index list signature mismatch: %d (%v) vs %d (%v)", sigReused, ok1, sigFresh, ok2)
	}

	// Deleting bbbb-2222 must remove it from reused index and childrenByParent.
	afterDelete := buildTrajectoriesIndexReusing(map[string]json.RawMessage{
		"aaaa-1111": rawAChanged,
	}, nextSummaries, reused)
	if _, exists := afterDelete.sigByID["bbbb-2222"]; exists {
		t.Fatalf("expected deleted bbbb-2222 absent from reused index")
	}
	if len(afterDelete.childrenByParent["aaaa-1111"]) != 0 {
		t.Fatalf("expected deleted child absent from childrenByParent, got %v", afterDelete.childrenByParent["aaaa-1111"])
	}
}

func TestCheckPlanMetaSingleCacheKeyAndWalkthroughSuppression(t *testing.T) {
	home := testutil.TempHome(t)
	agDir := filepath.Join(home, ".gemini", "antigravity")
	cid := "33333333-3333-3333-3333-333333333333"
	brainDir := filepath.Join(agDir, "brain", cid)
	if err := os.MkdirAll(brainDir, 0755); err != nil {
		t.Fatalf("mkdir brainDir: %v", err)
	}
	metaPath := filepath.Join(brainDir, "implementation_plan.md.metadata.json")
	if err := os.WriteFile(metaPath, []byte(`{"requestFeedback":true}`), 0644); err != nil {
		t.Fatalf("write metadata: %v", err)
	}

	defaultTrajCache.metadataCacheMu.Lock()
	defaultTrajCache.metadataCache = make(map[string]*metadataCacheEntry)
	defaultTrajCacheMuKeys := func() int { return len(defaultTrajCache.metadataCache) }
	defaultTrajCache.metadataCacheMu.Unlock()

	candidates := []string{agDir}
	if !checkPlanMetaNeedsFeedback(agDir, candidates, cid) {
		t.Fatalf("expected checkPlanMetaNeedsFeedback=true when requestFeedback=true and no walkthrough.md")
	}

	defaultTrajCache.metadataCacheMu.RLock()
	keyCount := defaultTrajCacheMuKeys()
	_, hasUnifiedKey := defaultTrajCache.metadataCache["plancheck:"+agDir+"\x00"+cid]
	defaultTrajCache.metadataCacheMu.RUnlock()
	if keyCount != 1 || !hasUnifiedKey {
		t.Fatalf("expected exactly 1 unified metadataCache key for cid, got count=%d hasUnified=%v", keyCount, hasUnifiedKey)
	}

	// Once walkthrough.md appears, requestFeedback must be suppressed immediately even within 20s TTL.
	if err := os.WriteFile(filepath.Join(brainDir, "walkthrough.md"), []byte("# Done\n"), 0644); err != nil {
		t.Fatalf("write walkthrough.md: %v", err)
	}
	if checkPlanMetaNeedsFeedback(agDir, candidates, cid) {
		t.Fatalf("expected walkthrough.md to immediately suppress requestFeedback")
	}

	defaultTrajCache.metadataCacheMu.RLock()
	keyCountAfter := defaultTrajCacheMuKeys()
	defaultTrajCache.metadataCacheMu.RUnlock()
	if keyCountAfter != 1 {
		t.Fatalf("expected metadataCache to still hold only 1 key after walkthrough suppression, got %d", keyCountAfter)
	}
}

func TestLoadCachedDiskConvIDsStableTTLAndMtimeInvalidation(t *testing.T) {
	convDir := filepath.Join(t.TempDir(), "conversations")
	if err := os.MkdirAll(convDir, 0755); err != nil {
		t.Fatalf("mkdir conversations: %v", err)
	}
	convA := filepath.Join(convDir, "conv-alpha.pb")
	if err := os.WriteFile(convA, []byte("a"), 0644); err != nil {
		t.Fatalf("write convA: %v", err)
	}

	diskConvIDsMu.Lock()
	diskConvIDsDir = ""
	diskConvIDsModNano = 0
	diskConvIDsAt = time.Time{}
	diskConvIDsMap = nil
	diskConvIDsMu.Unlock()

	ids1, ok := loadCachedDiskConvIDs(convDir)
	if !ok || len(ids1) != 1 {
		t.Fatalf("expected initial load with 1 conv, got ok=%v len=%d", ok, len(ids1))
	}
	if _, exists := ids1["conv-alpha"]; !exists {
		t.Fatalf("expected conv-alpha in initial map")
	}

	// Simulate >3s elapsed (e.g. 10s ago) with unchanged directory mtime -> must still hit 30s stable cache.
	diskConvIDsMu.Lock()
	diskConvIDsAt = time.Now().Add(-10 * time.Second)
	cachedAtBefore := diskConvIDsAt
	diskConvIDsMu.Unlock()

	ids2, ok := loadCachedDiskConvIDs(convDir)
	if !ok || len(ids2) != 1 {
		t.Fatalf("expected cached hit after >3s with unchanged mtime, got ok=%v len=%d", ok, len(ids2))
	}
	diskConvIDsMu.RLock()
	cachedAtAfter := diskConvIDsAt
	diskConvIDsMu.RUnlock()
	if !cachedAtAfter.Equal(cachedAtBefore) {
		t.Fatalf("expected cache hit without os.ReadDir refresh when mtime unchanged and elapsed < 30s")
	}

	// Adding a file and advancing directory mtime must immediately refresh.
	convB := filepath.Join(convDir, "conv-beta.db")
	if err := os.WriteFile(convB, []byte("b"), 0644); err != nil {
		t.Fatalf("write convB: %v", err)
	}
	bumped := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(convDir, bumped, bumped); err != nil {
		t.Fatalf("chtimes convDir: %v", err)
	}

	ids3, ok := loadCachedDiskConvIDs(convDir)
	if !ok || len(ids3) != 2 {
		t.Fatalf("expected immediate refresh with 2 convs after adding file, got ok=%v len=%d", ok, len(ids3))
	}
	if _, exists := ids3["conv-beta"]; !exists {
		t.Fatalf("expected conv-beta present immediately after mtime change")
	}

	// Removing a file and advancing directory mtime must also immediately refresh.
	if err := os.Remove(convA); err != nil {
		t.Fatalf("remove convA: %v", err)
	}
	bumped2 := bumped.Add(2 * time.Second)
	if err := os.Chtimes(convDir, bumped2, bumped2); err != nil {
		t.Fatalf("chtimes convDir 2: %v", err)
	}

	ids4, ok := loadCachedDiskConvIDs(convDir)
	if !ok || len(ids4) != 1 {
		t.Fatalf("expected immediate refresh with 1 conv after deleting file, got ok=%v len=%d", ok, len(ids4))
	}
	if _, exists := ids4["conv-alpha"]; exists {
		t.Fatalf("expected removed conv-alpha absent after mtime change")
	}
}

func TestAnnotationDirIndexConcurrentSingleflight(t *testing.T) {
	annDir := filepath.Join(t.TempDir(), "annotations")
	if err := os.MkdirAll(annDir, 0755); err != nil {
		t.Fatalf("mkdir annotations: %v", err)
	}
	if err := os.WriteFile(filepath.Join(annDir, "cid-1.pbtxt"), []byte("archived: true\n"), 0644); err != nil {
		t.Fatalf("write annotation: %v", err)
	}

	defaultTrajCache.annotationFieldsCacheMu.Lock()
	clear(defaultTrajCache.annotationDirIndex)
	defaultTrajCache.annotationFieldsCacheMu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !annotationFileExistsInDir(annDir, "cid-1.pbtxt") {
				t.Errorf("expected cid-1.pbtxt to exist")
			}
			if annotationFileExistsInDir(annDir, "cid-missing.pbtxt") {
				t.Errorf("expected cid-missing.pbtxt not to exist")
			}
		}()
	}
	wg.Wait()
}
