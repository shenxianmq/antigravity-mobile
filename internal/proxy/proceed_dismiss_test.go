package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"antigravity-mobile/internal/testutil"
)

type recordingAlertClearSink struct {
	mu     sync.Mutex
	events []struct {
		cascadeID   string
		dismissKey  string
		finalStatus string
	}
	done chan struct{}
}

func (s *recordingAlertClearSink) OnTrajectoryUpdate(*TrajectoryDetails) {}

func (s *recordingAlertClearSink) OnCascadeAlertCleared(cascadeID, dismissKey, finalStatus string) {
	s.mu.Lock()
	s.events = append(s.events, struct {
		cascadeID   string
		dismissKey  string
		finalStatus string
	}{cascadeID, dismissKey, finalStatus})
	s.mu.Unlock()
	if s.done != nil {
		select {
		case s.done <- struct{}{}:
		default:
		}
	}
}

func TestProceedDismissPersistenceAndStepAdvancement(t *testing.T) {
	testutil.TempHome(t)
	cid := "11111111-1111-1111-1111-111111111111"

	if IsProceedDismissed(cid, 122) {
		t.Fatalf("expected fresh cascade not dismissed")
	}

	MarkProceedDismissed(cid, 122)
	if !IsProceedDismissed(cid, 122) {
		t.Fatalf("expected cascade dismissed at step 122")
	}
	if !IsProceedDismissed(cid, 100) {
		t.Fatalf("expected cascade dismissed for step <= 122")
	}
	if IsProceedDismissed(cid, 123) {
		t.Fatalf("expected dismissal to auto-expire when conversation advances past step 122")
	}

	// Simulate gateway restart by resetting in-memory loaded flag and verifying reload from disk.
	dismissedProceedMu.Lock()
	dismissedProceedLoaded = false
	dismissedProceedSteps = nil
	dismissedProceedMu.Unlock()

	if !IsProceedDismissed(cid, 122) {
		t.Fatalf("expected dismissal to persist across reload from dismissed_proceed.json")
	}

	ClearProceedDismissed(cid)
	if IsProceedDismissed(cid, 122) {
		t.Fatalf("expected ClearProceedDismissed to remove persisted record")
	}
}

func TestHandleDismissProceedAndArchiveTriggerAlertClear(t *testing.T) {
	testutil.TempHome(t)
	cid := "22222222-2222-2222-2222-222222222222"

	p := &Proxy{}
	sink := &recordingAlertClearSink{done: make(chan struct{}, 4)}
	p.SetNotificationSink(sink)

	// 1. POST /gateway/cascade/proceed/dismiss
	body, _ := json.Marshal(map[string]interface{}{
		"cascadeId":  cid,
		"totalSteps": 122,
	})
	req := httptest.NewRequest(http.MethodPost, "/gateway/cascade/proceed/dismiss", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from /gateway/cascade/proceed/dismiss, got %d: %s", rec.Code, rec.Body.String())
	}
	if !IsProceedDismissed(cid, 122) {
		t.Fatalf("expected cascade to be marked dismissed at step 122")
	}
	select {
	case <-sink.done:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for OnCascadeAlertCleared after dismiss")
	}

	// 2. POST /gateway/cascade/archive (archived=true) should also clear alerts
	archBody, _ := json.Marshal(map[string]interface{}{
		"cascadeId": cid,
		"archived":  true,
	})
	archReq := httptest.NewRequest(http.MethodPost, "/gateway/cascade/archive", bytes.NewReader(archBody))
	archRec := httptest.NewRecorder()
	p.ServeHTTP(archRec, archReq)

	if archRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from /gateway/cascade/archive, got %d: %s", archRec.Code, archRec.Body.String())
	}
	select {
	case <-sink.done:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for OnCascadeAlertCleared after archive")
	}

	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.events) != 2 {
		t.Fatalf("expected 2 alert-clear events, got %d", len(sink.events))
	}
	if sink.events[0].cascadeID != cid || sink.events[0].dismissKey != "proceed:122" {
		t.Fatalf("unexpected dismiss event: %+v", sink.events[0])
	}
	if sink.events[1].cascadeID != cid || sink.events[1].dismissKey != "archived" {
		t.Fatalf("unexpected archive event: %+v", sink.events[1])
	}
}

func TestIsCascadeArchivedChecksSummaryAndDisk(t *testing.T) {
	testutil.TempHome(t)
	cid := "33333333-3333-3333-3333-333333333333"

	if IsCascadeArchived(cid, map[string]interface{}{}) {
		t.Fatalf("expected unarchived session to return false")
	}
	if !IsCascadeArchived(cid, map[string]interface{}{
		"annotations": map[string]interface{}{"archived": true},
	}) {
		t.Fatalf("expected summary annotations.archived=true to return true")
	}

	writeAnnotationArchived(cid, true)
	if !IsCascadeArchived(cid, map[string]interface{}{}) {
		t.Fatalf("expected disk annotation archived:true to return true even when summary omits it")
	}
	writeAnnotationArchived(cid, false)
	if IsCascadeArchived(cid, map[string]interface{}{}) {
		t.Fatalf("expected unarchived disk annotation to return false")
	}
}

func TestHandleDismissAttentionErrorAndInteractionWithAutoRevive(t *testing.T) {
	testutil.TempHome(t)
	cid := "44444444-4444-4444-4444-444444444444"

	p := &Proxy{}
	sink := &recordingAlertClearSink{done: make(chan struct{}, 4)}
	p.SetNotificationSink(sink)

	// 1. Dismiss error at step 50
	body, _ := json.Marshal(map[string]interface{}{
		"cascadeId":  cid,
		"kind":       "error",
		"totalSteps": 50,
	})
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gateway/cascade/attention/dismiss", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}
	if !IsErrorDismissed(cid, 50) {
		t.Fatalf("expected error dismissed at step 50")
	}
	if IsErrorDismissed(cid, 51) {
		t.Fatalf("expected error dismissal to auto-revive at step 51")
	}
	if IsInteractionDismissed(cid, 50) {
		t.Fatalf("expected interaction NOT dismissed when only kind=error")
	}

	// 2. Dismiss interaction at step 50
	body2, _ := json.Marshal(map[string]interface{}{
		"cascadeId":  cid,
		"kind":       "interaction",
		"totalSteps": 50,
	})
	rec2 := httptest.NewRecorder()
	p.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/gateway/cascade/attention/dismiss", bytes.NewReader(body2)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", rec2.Code)
	}
	if !IsInteractionDismissed(cid, 50) || !IsAnyAttentionDismissed(cid, 50) {
		t.Fatalf("expected interaction dismissed at step 50")
	}

	// 3. ApplySummaryEnrichmentToMap suppresses active error & needsInput while marking dismissed flags
	s := map[string]interface{}{"status": "CASCADE_RUN_STATUS_ERROR"}
	ApplySummaryEnrichmentToMap(s, SummaryEnrichment{
		CascadeID:          cid,
		StepCount:          50,
		HasError:           true,
		HasPendingInteract: true,
		ErrorMessage:       "upstream failed",
	}, map[string]bool{})
	if s["hasError"] != false || s["errorDismissed"] != true || s["interactionDismissed"] != true || s["attentionDismissed"] != true {
		t.Fatalf("expected dismissed flags & suppressed error, got %+v", s)
	}
	if s["needsInput"] != false {
		t.Fatalf("expected needsInput=false when interaction dismissed, got %+v", s["needsInput"])
	}

	// 4. Restore clears dismissal
	body3, _ := json.Marshal(map[string]interface{}{
		"cascadeId": cid,
		"kind":      "all",
		"restore":   true,
	})
	rec3 := httptest.NewRecorder()
	p.ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/gateway/cascade/attention/dismiss", bytes.NewReader(body3)))
	if rec3.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on restore, got %d", rec3.Code)
	}
	if IsErrorDismissed(cid, 50) || IsInteractionDismissed(cid, 50) {
		t.Fatalf("expected restore=true to clear all attention dismissals")
	}
}

func TestAttentionRevisionMonotonicReloadAndDataDirIsolation(t *testing.T) {
	testutil.TempHome(t)
	cid := "55555555-5555-5555-5555-555555555555"

	if got := AttentionRevision(cid); got != 0 {
		t.Fatalf("expected initial AttentionRevision=0, got %d", got)
	}

	p := &Proxy{}
	postJSON := func(path string, payload map[string]interface{}) map[string]interface{} {
		t.Helper()
		b, _ := json.Marshal(payload)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b)))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST %s returned %d: %s", path, rec.Code, rec.Body.String())
		}
		var out map[string]interface{}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s response: %v", path, err)
		}
		return out
	}

	// 1. Dismiss error returns positive attentionRev
	resp1 := postJSON("/gateway/cascade/attention/dismiss", map[string]interface{}{
		"cascadeId":  cid,
		"kind":       "error",
		"totalSteps": 10,
	})
	rev1 := int64(resp1["attentionRev"].(float64))
	if rev1 <= 0 {
		t.Fatalf("expected positive attentionRev on dismiss, got %d", rev1)
	}

	// 2. Idempotent re-dismiss strictly advances attentionRev
	resp2 := postJSON("/gateway/cascade/attention/dismiss", map[string]interface{}{
		"cascadeId":  cid,
		"kind":       "error",
		"totalSteps": 10,
	})
	rev2 := int64(resp2["attentionRev"].(float64))
	if rev2 <= rev1 {
		t.Fatalf("expected monotonic advance on re-dismiss: rev2=%d <= rev1=%d", rev2, rev1)
	}

	// 3. Cold-start reload: resetting in-memory maps still resolves persisted UpdatedAtMs via AttentionRevision directly
	dismissedAttentionMu.Lock()
	dismissedAttentionLoaded = false
	dismissedAttentionEntries = nil
	dismissedAttentionRevs = nil
	dismissedAttentionMu.Unlock()

	if reloaded := AttentionRevision(cid); reloaded <= 0 {
		t.Fatalf("expected AttentionRevision to load persisted rev from disk after restart, got %d", reloaded)
	}

	// 4. Legacy /gateway/cascade/proceed/dismiss also advances and returns attentionRev
	resp3 := postJSON("/gateway/cascade/proceed/dismiss", map[string]interface{}{
		"cascadeId":  cid,
		"totalSteps": 10,
	})
	rev3 := int64(resp3["attentionRev"].(float64))
	if rev3 <= rev2 {
		t.Fatalf("expected HandleDismissProceed to advance attentionRev: rev3=%d <= rev2=%d", rev3, rev2)
	}

	// 5. Restore (including idempotent no-op restore) strictly advances attentionRev
	resp4 := postJSON("/gateway/cascade/attention/dismiss", map[string]interface{}{
		"cascadeId": cid,
		"kind":      "all",
		"restore":   true,
	})
	rev4 := int64(resp4["attentionRev"].(float64))
	if rev4 <= rev3 {
		t.Fatalf("expected restore to advance attentionRev: rev4=%d <= rev3=%d", rev4, rev3)
	}
	resp5 := postJSON("/gateway/cascade/attention/dismiss", map[string]interface{}{
		"cascadeId": cid,
		"kind":      "all",
		"restore":   true,
	})
	rev5 := int64(resp5["attentionRev"].(float64))
	if rev5 <= rev4 {
		t.Fatalf("expected idempotent restore to advance attentionRev: rev5=%d <= rev4=%d", rev5, rev4)
	}

	// 6. Switching dataDir resets in-memory revs so prior home state does not leak
	t.Setenv("MULTIGRAVITY_DATA_DIR", t.TempDir())
	if isolated := AttentionRevision(cid); isolated != 0 {
		t.Fatalf("expected isolated dataDir to start at AttentionRevision=0, got %d", isolated)
	}
}

func TestAttentionDismissSnapshotAtomicAndStreamFingerprint(t *testing.T) {
	testutil.TempHome(t)
	cid := "66666666-6666-6666-6666-666666666666"
	defer ClearTrajectoryCache(cid)

	var raw upstreamTrajectoryResp
	if err := json.Unmarshal([]byte(`{
		"status": "CASCADE_RUN_STATUS_ERROR",
		"trajectory": {
			"cascadeId": "66666666-6666-6666-6666-666666666666",
			"steps": [
				{"type": "CORTEX_STEP_TYPE_USER_INPUT", "status": "CORTEX_STEP_STATUS_DONE", "userInput": {"userResponse": "check"}},
				{"type": "CORTEX_STEP_TYPE_ERROR_MESSAGE", "status": "CORTEX_STEP_STATUS_ERROR", "errorMessage": {"error": {"userErrorMessage": "boom"}}}
			]
		}
	}`), &raw); err != nil {
		t.Fatalf("unmarshal test trajectory: %v", err)
	}

	p := &Proxy{}
	// Snapshot taken BEFORE dismiss
	beforeSnap := p.ParseTrajectoryDetailsCached(&raw)
	if beforeSnap.ErrorDismissed {
		t.Fatalf("expected ErrorDismissed=false before dismiss")
	}
	if beforeSnap.AttentionRev != 0 {
		t.Fatalf("expected beforeSnap.AttentionRev=0, got %d", beforeSnap.AttentionRev)
	}

	// Concurrent dismiss mutates global attentionRev AFTER beforeSnap was produced
	MarkAttentionDismissed(cid, "error", beforeSnap.TotalSteps)
	liveRev := AttentionRevision(cid)
	if liveRev <= 0 {
		t.Fatalf("expected live AttentionRevision > 0, got %d", liveRev)
	}

	// The pre-mutation snapshot MUST retain its original rev (0), never stamped with liveRev
	if beforeSnap.AttentionRev != 0 || beforeSnap.ErrorDismissed {
		t.Fatalf("pre-mutation snapshot must stay frozen: ErrorDismissed=%v AttentionRev=%d", beforeSnap.ErrorDismissed, beforeSnap.AttentionRev)
	}

	// A fresh parse observes BOTH ErrorDismissed=true AND AttentionRev=liveRev atomically
	afterSnap := p.ParseTrajectoryDetailsCached(&raw)
	if !afterSnap.ErrorDismissed || afterSnap.AttentionRev != liveRev {
		t.Fatalf("expected post-dismiss snapshot ErrorDismissed=true & AttentionRev=%d, got %v / %d", liveRev, afterSnap.ErrorDismissed, afterSnap.AttentionRev)
	}

	// StreamUpdatePayload.Fingerprint must differentiate differing AttentionRev
	fpA := (&StreamUpdatePayload{Type: "update", CascadeID: cid, Status: "CASCADE_RUN_STATUS_ERROR", ErrorDismissed: true, AttentionRev: liveRev}).Fingerprint()
	fpB := (&StreamUpdatePayload{Type: "update", CascadeID: cid, Status: "CASCADE_RUN_STATUS_ERROR", ErrorDismissed: true, AttentionRev: liveRev + 1}).Fingerprint()
	if fpA == fpB {
		t.Fatalf("expected StreamUpdatePayload.Fingerprint to change when AttentionRev advances")
	}
}

func TestMarkErrorViewedOnSingleReadClearsBadgeAndAutoRevives(t *testing.T) {
	testutil.TempHome(t)
	cid := "77777777-7777-7777-7777-777777777777"
	defer ClearTrajectoryCache(cid)
	defer ClearAttentionDismissed(cid, "all")

	// Zero step count must never be recorded as a viewed watermark (would suppress future errors forever).
	if MarkErrorViewed(cid, 0) {
		t.Fatalf("expected MarkErrorViewed(cid, 0) to return false")
	}

	var raw upstreamTrajectoryResp
	if err := json.Unmarshal([]byte(`{
		"status": "CASCADE_RUN_STATUS_ERROR",
		"trajectory": {
			"cascadeId": "77777777-7777-7777-7777-777777777777",
			"steps": [
				{"type": "CORTEX_STEP_TYPE_USER_INPUT", "status": "CORTEX_STEP_STATUS_DONE", "userInput": {"userResponse": "run"}},
				{"type": "CORTEX_STEP_TYPE_ERROR_MESSAGE", "status": "CORTEX_STEP_STATUS_ERROR", "errorMessage": {"error": {"userErrorMessage": "network timeout"}}}
			]
		}
	}`), &raw); err != nil {
		t.Fatalf("unmarshal test trajectory: %v", err)
	}

	p := &Proxy{}
	// Record viewed error at step 2
	if !MarkErrorViewed(cid, 2) {
		t.Fatalf("expected MarkErrorViewed(cid, 2) to return true")
	}
	if !IsErrorDismissed(cid, 2) || !IsErrorViewed(cid, 2) {
		t.Fatalf("expected error dismissed & viewed at step 2")
	}
	if IsErrorExplicitlyDismissed(cid, 2) || IsAnyAttentionDismissed(cid, 2) {
		t.Fatalf("expected viewed error NOT to count as explicitly ignored")
	}

	// Summary enrichment clears active error without stamping attentionDismissed ("已忽略").
	s := map[string]interface{}{
		"status":                          "CASCADE_RUN_STATUS_ERROR",
		"stepCount":                       2,
		"latestExecutorTerminationReason": "EXECUTOR_TERMINATION_REASON_ERROR",
	}
	ApplySummaryEnrichmentToMap(s, SummaryEnrichment{
		CascadeID:    cid,
		StepCount:    2,
		HasError:     true,
		ErrorMessage: "network timeout",
	}, map[string]bool{})
	if s["hasError"] != false || s["errorDismissed"] != true || s["errorViewed"] != true || s["status"] != "CASCADE_RUN_STATUS_IDLE" {
		t.Fatalf("unexpected enriched summary for viewed error: %+v", s)
	}
	if s["attentionDismissed"] == true {
		t.Fatalf("expected viewed error NOT to set attentionDismissed=true, got %+v", s)
	}
	cs := ComputeCanonicalSummaryState(s, 0, time.Now())
	if cs.ResolvedStatus != ResolvedStatusIdle || cs.TriageBucket != TriageBucketCompleted || cs.ActiveTier != -1 {
		t.Fatalf("expected viewed error canonical state IDLE/completed/-1, got %+v", cs)
	}

	// Trajectory parse marks ErrorDismissed=true, ErrorViewed=true, AttentionDismissed=false.
	snap := p.ParseTrajectoryDetailsCached(&raw)
	if !snap.ErrorDismissed || !snap.ErrorViewed || snap.AttentionDismissed {
		t.Fatalf("unexpected trajectory flags for viewed error: ErrorDismissed=%v ErrorViewed=%v AttentionDismissed=%v",
			snap.ErrorDismissed, snap.ErrorViewed, snap.AttentionDismissed)
	}
	// Managed queue must remain paused on viewed-only errors until user continues or explicitly ignores.
	if !hasActiveBlockingWorkForQueue(&snap) {
		t.Fatalf("expected managed queue to stay paused for view-only error")
	}

	// StreamUpdatePayload.Fingerprint differentiates ErrorViewed true vs false.
	fpViewed := (&StreamUpdatePayload{Type: "update", CascadeID: cid, Status: "CASCADE_RUN_STATUS_ERROR", ErrorDismissed: true, ErrorViewed: true}).Fingerprint()
	fpExplicit := (&StreamUpdatePayload{Type: "update", CascadeID: cid, Status: "CASCADE_RUN_STATUS_ERROR", ErrorDismissed: true, ErrorViewed: false}).Fingerprint()
	if fpViewed == fpExplicit {
		t.Fatalf("expected StreamUpdatePayload.Fingerprint to differentiate ErrorViewed")
	}

	// Advancing to step 3 auto-revives error detection.
	if IsErrorDismissed(cid, 3) || IsErrorViewed(cid, 3) {
		t.Fatalf("expected viewed error watermark to auto-revive at step 3")
	}

	// Explicit manual dismissal upgrades to explicit ignore and unblocks managed queue.
	MarkAttentionDismissed(cid, "error", 2)
	if !IsErrorExplicitlyDismissed(cid, 2) || IsErrorViewed(cid, 2) {
		t.Fatalf("expected explicit dismiss to supersede viewed flag")
	}
	snapExplicit := p.ParseTrajectoryDetailsCached(&raw)
	if !snapExplicit.ErrorDismissed || snapExplicit.ErrorViewed || !snapExplicit.AttentionDismissed {
		t.Fatalf("unexpected flags after explicit dismiss: %+v", snapExplicit)
	}
	if hasActiveBlockingWorkForQueue(&snapExplicit) {
		t.Fatalf("expected explicit error dismissal to unblock managed queue")
	}

	// ClearAttentionDismissed("all") clears both explicit and viewed error watermarks.
	ClearAttentionDismissed(cid, "all")
	if IsErrorDismissed(cid, 2) || IsErrorViewed(cid, 2) || IsErrorExplicitlyDismissed(cid, 2) {
		t.Fatalf("expected ClearAttentionDismissed(all) to clear all error watermarks")
	}
}

func TestUpdateConversationAnnotations_SingleReadAutoClearsErrorBulkDoesNot(t *testing.T) {
	testutil.TempHome(t)
	cidSingle := "88888888-8888-8888-8888-888888888881"
	cidBulkA := "88888888-8888-8888-8888-888888888882"
	cidBulkB := "88888888-8888-8888-8888-888888888883"
	defer ClearAttentionDismissed(cidSingle, "all")
	defer ClearAttentionDismissed(cidBulkA, "all")
	defer ClearAttentionDismissed(cidBulkB, "all")

	p, _ := newMockTLSProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	})
	port, _ := p.ActiveUpstream()

	seedErrSummary := func(cid string, steps int) {
		raw, _ := json.Marshal(map[string]interface{}{
			"status":                          "CASCADE_RUN_STATUS_ERROR",
			"stepCount":                       steps,
			"hasError":                        true,
			"latestExecutorTerminationReason": "EXECUTOR_TERMINATION_REASON_ERROR",
			"lastModifiedTime":                time.Now().UTC().Add(-time.Minute).Format(time.RFC3339),
		})
		p.allTrajectories.mu.Lock()
		if p.allTrajectories.entries == nil {
			p.allTrajectories.entries = make(map[string]json.RawMessage)
		}
		p.allTrajectories.entries[cid] = raw
		p.allTrajectories.mu.Unlock()
		p.summariesHub.mu.Lock()
		if p.summariesHub.entries == nil {
			p.summariesHub.entries = make(map[string]json.RawMessage)
		}
		p.summariesHub.port = port
		p.summariesHub.entries[cid] = raw
		p.summariesHub.mu.Unlock()
	}
	seedErrSummary(cidBulkA, 8)
	seedErrSummary(cidBulkB, 9)

	// 1. Bulk mark-read (>1 cascadeId) must NOT silently clear errors on unopened conversations.
	bulkBody, _ := json.Marshal(map[string]interface{}{
		"cascadeIds": []string{cidBulkA, cidBulkB},
		"annotations": map[string]interface{}{
			"markedAsUnread":   false,
			"lastUserViewTime": time.Now().UTC().Format(time.RFC3339Nano),
		},
		"mergeAnnotations": true,
	})
	recBulk := httptest.NewRecorder()
	p.ServeHTTP(recBulk, httptest.NewRequest(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/UpdateConversationAnnotations", bytes.NewReader(bulkBody)))
	if recBulk.Code != http.StatusOK {
		t.Fatalf("bulk UpdateConversationAnnotations failed: %d %s", recBulk.Code, recBulk.Body.String())
	}
	if IsErrorDismissed(cidBulkA, 8) || IsErrorDismissed(cidBulkB, 9) {
		t.Fatalf("bulk mark-read must not auto-dismiss errors on unopened conversations")
	}

	// 2. Single-conversation read (opening the errored chat) auto-clears the error at step 12.
	// Seed right before the request because the bulk UpdateConversationAnnotations above calls
	// invalidateAllTrajectories(), clearing the in-memory summary snapshot.
	seedErrSummary(cidSingle, 12)
	singleBody, _ := json.Marshal(map[string]interface{}{
		"cascadeIds": []string{cidSingle},
		"annotations": map[string]interface{}{
			"markedAsUnread":   false,
			"lastUserViewTime": time.Now().UTC().Format(time.RFC3339Nano),
		},
		"mergeAnnotations": true,
	})
	recSingle := httptest.NewRecorder()
	p.ServeHTTP(recSingle, httptest.NewRequest(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/UpdateConversationAnnotations", bytes.NewReader(singleBody)))
	if recSingle.Code != http.StatusOK {
		t.Fatalf("single UpdateConversationAnnotations failed: %d %s", recSingle.Code, recSingle.Body.String())
	}
	if !IsErrorDismissed(cidSingle, 12) || !IsErrorViewed(cidSingle, 12) {
		t.Fatalf("expected single-conversation read to mark error viewed at step 12")
	}
	if IsErrorExplicitlyDismissed(cidSingle, 12) {
		t.Fatalf("expected single-conversation read NOT to mark explicit ignore")
	}
	if IsErrorDismissed(cidSingle, 13) {
		t.Fatalf("expected new error at step 13 to auto-revive")
	}
}
