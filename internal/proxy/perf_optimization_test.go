package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestFetchWatcherSummariesUsesParsedIndexWithoutMarshalingBody(t *testing.T) {
	p := &Proxy{activePort: 59123, activeToken: "tok-watcher"}

	p.applyReactiveSummaryUpdates(59123, "tok-watcher", map[string]json.RawMessage{
		"parent-1": json.RawMessage(`{"status":"CASCADE_RUN_STATUS_IDLE","stepCount":12,"summary":"Fallback Summary","annotations":{"title":"Main Task","archived":false}}`),
		"sub-1":    json.RawMessage(`{"status":"CASCADE_RUN_STATUS_RUNNING","stepCount":3,"trajectoryMetadata":{"parentConversationId":"parent-1"}}`),
		"btw-1":    json.RawMessage(`{"status":"CASCADE_RUN_STATUS_IDLE","stepCount":2,"trajectoryType":"CORTEX_TRAJECTORY_TYPE_SIDE_QUESTION"}`),
		"arch-1":   json.RawMessage(`{"status":"CASCADE_RUN_STATUS_IDLE","stepCount":5,"summary":"Old Task","annotations":{"archived":true}}`),
	}, true)

	// Delta update touches only one entry and keeps s.body == nil.
	p.applyReactiveSummaryUpdates(59123, "tok-watcher", map[string]json.RawMessage{
		"parent-1": json.RawMessage(`{"status":"CASCADE_RUN_STATUS_IDLE","stepCount":15,"summary":"Fallback Summary","annotations":{"title":"Main Task Updated","archived":false}}`),
	}, false)

	summaries, runningSubagents, err := p.FetchWatcherSummariesWithMaxAge(30 * time.Second)
	if err != nil {
		t.Fatalf("FetchWatcherSummariesWithMaxAge failed: %v", err)
	}

	// Must NOT have triggered lazy JSON serialization of the full summaries map.
	p.allTrajectories.mu.Lock()
	bodyAfter := p.allTrajectories.body
	p.allTrajectories.mu.Unlock()
	if bodyAfter != nil {
		t.Fatalf("expected allTrajectories.body to stay nil (zero marshal/unmarshal), got %d bytes", len(bodyAfter))
	}

	if _, ok := summaries["sub-1"]; ok {
		t.Fatalf("expected subagent sub-1 to be filtered from watcher summaries")
	}
	if _, ok := summaries["btw-1"]; ok {
		t.Fatalf("expected side-question btw-1 to be filtered from watcher summaries")
	}
	if !runningSubagents["parent-1"] {
		t.Fatalf("expected runningSubagents[parent-1] = true")
	}

	parent, ok := summaries["parent-1"]
	if !ok {
		t.Fatalf("expected parent-1 in watcher summaries")
	}
	if parent.StepCount != 15 || parent.Title != "Main Task Updated" || parent.Archived {
		t.Fatalf("unexpected parent summary: %+v", parent)
	}

	arch, ok := summaries["arch-1"]
	if !ok || !arch.Archived || arch.Summary != "Old Task" {
		t.Fatalf("unexpected archived summary: ok=%v meta=%+v", ok, arch)
	}
}

func TestTrajectoryCacheRawJSONByteBudgetEviction(t *testing.T) {
	origMaxSize := maxTrajCacheSize
	origRawBudget := maxTrajRawJSONTotalBytes
	t.Cleanup(func() {
		maxTrajCacheSize = origMaxSize
		maxTrajRawJSONTotalBytes = origRawBudget
	})
	maxTrajCacheSize = 10
	maxTrajRawJSONTotalBytes = 1024

	tc := NewTrajectoryCache()
	now := time.Now()
	tc.trajCache["oldest"] = &trajectoryCacheEntry{
		fetchedAt: now.Add(-3 * time.Minute),
		data:      &upstreamTrajectoryResp{NumTotalSteps: 1},
		rawJSON:   make([]byte, 600),
	}
	tc.trajCache["middle"] = &trajectoryCacheEntry{
		fetchedAt: now.Add(-2 * time.Minute),
		data:      &upstreamTrajectoryResp{NumTotalSteps: 2},
		rawJSON:   make([]byte, 600),
	}
	tc.trajCache["newest"] = &trajectoryCacheEntry{
		fetchedAt: now.Add(-1 * time.Minute),
		data:      &upstreamTrajectoryResp{NumTotalSteps: 3},
		rawJSON:   make([]byte, 600),
	}

	tc.evictTrajCacheLocked()

	totalRaw := 0
	for _, entry := range tc.trajCache {
		totalRaw += len(entry.rawJSON)
		if entry.data == nil {
			t.Fatalf("expected parsed data to remain intact after rawJSON eviction")
		}
	}
	if totalRaw > 1024 {
		t.Fatalf("expected total rawJSON <= 1024, got %d", totalRaw)
	}
	if len(tc.trajCache["oldest"].rawJSON) != 0 {
		t.Fatalf("expected oldest rawJSON to be evicted")
	}
	if len(tc.trajCache["middle"].rawJSON) != 0 {
		t.Fatalf("expected middle rawJSON to be evicted so total fits within 1024 bytes")
	}
	if len(tc.trajCache["newest"].rawJSON) != 600 {
		t.Fatalf("expected newest rawJSON to remain cached, got %d", len(tc.trajCache["newest"].rawJSON))
	}
}

func TestCustomAIAssistCircuitBreakerOn503AndBypassRecovery(t *testing.T) {
	origCooldown := customAIAssistCircuitCooldown
	origThreshold := customAIAssistCircuitThreshold
	t.Cleanup(func() {
		customAIAssistCircuitCooldown = origCooldown
		customAIAssistCircuitThreshold = origThreshold
		resetCustomAIAssistCircuitBreaker()
	})
	resetCustomAIAssistCircuitBreaker()
	customAIAssistCircuitCooldown = 30 * time.Second
	customAIAssistCircuitThreshold = 2

	var hits atomic.Int32
	var returnOK atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if !returnOK.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"no gpu node available"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"OK"}}]}`))
	}))
	defer srv.Close()

	// Two consecutive 503 errors open the circuit.
	for i := 0; i < 2; i++ {
		_, err := callCustomAIAssistEndpoint(context.Background(), AIAssistEngineOpenAI, "", srv.URL, "hy-mt2-dev", "hello")
		if err == nil {
			t.Fatalf("attempt %d: expected 503 error", i+1)
		}
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("expected 2 upstream hits, got %d", got)
	}

	// Third normal call must fail fast without hitting upstream.
	_, err := callCustomAIAssistEndpoint(context.Background(), AIAssistEngineOpenAI, "", srv.URL, "hy-mt2-dev", "hello again")
	if !errors.Is(err, errCustomAIAssistCircuitOpen) {
		t.Fatalf("expected errCustomAIAssistCircuitOpen, got %v", err)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("expected circuit breaker to suppress upstream hit, got %d hits", got)
	}

	// Explicit probe bypasses cooldown, succeeds once upstream recovers, and closes the circuit.
	returnOK.Store(true)
	reply, err := callCustomAIAssistEndpoint(withBypassCustomAIAssistCircuit(context.Background()), AIAssistEngineOpenAI, "", srv.URL, "hy-mt2-dev", "OK")
	if err != nil || reply != "OK" {
		t.Fatalf("expected bypass probe to recover, got reply=%q err=%v", reply, err)
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("expected 3 upstream hits after probe, got %d", got)
	}

	// Subsequent normal call should now pass through cleanly.
	reply, err = callCustomAIAssistEndpoint(context.Background(), AIAssistEngineOpenAI, "", srv.URL, "hy-mt2-dev", "hello recovered")
	if err != nil || reply != "OK" {
		t.Fatalf("expected normal call after recovery to succeed, got reply=%q err=%v", reply, err)
	}
	if got := hits.Load(); got != 4 {
		t.Fatalf("expected 4 upstream hits after recovery, got %d", got)
	}
}

func TestEnrichTrajectoryEntriesSkipsArchivedWithoutEnvelopeMarshal(t *testing.T) {
	p := &Proxy{activePort: 59124, activeToken: "tok-delta"}

	p.applyReactiveSummaryUpdates(59124, "tok-delta", map[string]json.RawMessage{
		"active-1":   json.RawMessage(`{"status":"CASCADE_RUN_STATUS_RUNNING","stepCount":10,"summary":"Active Task","lastModifiedTime":"2026-12-05T10:00:00Z","annotations":{"archived":false}}`),
		"archived-1": json.RawMessage(`{"status":"CASCADE_RUN_STATUS_IDLE","stepCount":8,"summary":"Archived One","lastModifiedTime":"2026-11-01T10:00:00Z","annotations":{"archived":true}}`),
		"archived-2": json.RawMessage(`{"status":"CASCADE_RUN_STATUS_IDLE","stepCount":12,"summary":"Archived Two","lastModifiedTime":"2026-11-02T10:00:00Z","annotations":{"archived":true}}`),
	}, true)

	entries, idx, err := p.fetchAllTrajectoriesEntriesMaxAge(context.Background(), 59124, "tok-delta", 15*time.Second)
	if err != nil {
		t.Fatalf("fetchAllTrajectoriesEntriesMaxAge failed: %v", err)
	}
	respBytes, perID, archivedCount, err := p.enrichTrajectoryEntries(context.Background(), entries, idx, nil, 59124, "tok-delta", true, false, true, false, false)
	if err != nil {
		t.Fatalf("enrichTrajectoryEntries failed: %v", err)
	}
	if respBytes != nil {
		t.Fatalf("expected nil respBytes when needRespBytes=false, got %d bytes", len(respBytes))
	}
	if archivedCount != 2 {
		t.Fatalf("expected archivedCount=2, got %d", archivedCount)
	}
	if len(perID) != 1 || perID["active-1"] == nil {
		t.Fatalf("expected only active-1 in perID, got %d entries", len(perID))
	}

	// Ensure full envelope body was never serialized.
	p.allTrajectories.mu.Lock()
	bodyAfter := p.allTrajectories.body
	p.allTrajectories.mu.Unlock()
	if bodyAfter != nil {
		t.Fatalf("expected allTrajectories.body to remain nil, got %d bytes", len(bodyAfter))
	}

	// Fast-path prewarm classification on stamped activeTier JSON.
	if cand, ok := classifyPrewarmCandidate("active-1", perID["active-1"]); !ok || cand.priority != 4 {
		t.Fatalf("expected enriched running entry to classify as priority 4, got ok=%v cand=%+v", ok, cand)
	}
	inactiveStamped := json.RawMessage(`{"status":"CASCADE_RUN_STATUS_IDLE","resolvedStatus":"IDLE","activeTier":-1,"stepCount":5}`)
	if _, ok := classifyPrewarmCandidate("idle-old", inactiveStamped); ok {
		t.Fatalf("expected activeTier:-1 entry to be rejected on fast path")
	}
}
