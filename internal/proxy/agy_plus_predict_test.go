package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"antigravity-mobile/internal/inspector"
)

func TestHandleAIAssistNextPromptInject_MultiChipAndSignature(t *testing.T) {
	origOverride := agyPlusPredictInfoPathOverride
	agyPlusPredictInfoPathOverride = filepath.Join(t.TempDir(), "nonexistent.json")
	defer func() { agyPlusPredictInfoPathOverride = origOverride }()

	t.Setenv("MULTIGRAVITY_DATA_DIR", t.TempDir())
	p := NewProxy(inspector.NewInspector(time.Second))
	// NextPromptEnabled stays false by default; external injection must still work.
	cascadeID := "11111111-2222-3333-4444-555555555555"

	body := `{"cascadeId":"` + cascadeID + `","suggestions":["直接落地并跑单测","先看下 diff 再提交","  直接落地并跑单测  ","顺手重装 mgy 验证"],"source":"predicted"}`
	req := httptest.NewRequest(http.MethodPost, "/gateway/ai-assist/next-prompt/inject", strings.NewReader(body))
	rec := httptest.NewRecorder()
	p.HandleAIAssistNextPromptInject(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	if sig := p.nextPromptSignature(cascadeID); sig == "" {
		t.Fatal("expected non-empty nextPromptSignature for injected suggestions even when NextPromptEnabled=false")
	}

	details := &TrajectoryDetails{
		CascadeID:  cascadeID,
		Status:     "CASCADE_RUN_STATUS_IDLE",
		TotalSteps: 4,
		AllMessages: []CascadeMessageItem{
			{ID: "u1", Role: "user", Text: "帮我查一下这个问题"},
			{ID: "a1", Role: "agent", Text: "已经定位到原因，接下来可以直接改代码或者先看 diff。"},
		},
	}

	sugs, src := p.ResolveOrScheduleNextPrompt(cascadeID, details, nil, false)
	if src != SuggestionSourcePredicted {
		t.Fatalf("source=%q want=%q", src, SuggestionSourcePredicted)
	}
	if len(sugs) != 3 || sugs[0] != "直接落地并跑单测" || sugs[1] != "先看下 diff 再提交" || sugs[2] != "顺手重装 mgy 验证" {
		t.Fatalf("unexpected suggestions: %#v", sugs)
	}

	// Must stay suppressed while the conversation is actively running, and clear stale (>5s) injected suggestions for the next turn.
	p.nextPrompt.mu.Lock()
	if entry, ok := p.nextPrompt.injected[cascadeID]; ok {
		entry.UpdatedAt = time.Now().Add(-10 * time.Second)
		p.nextPrompt.injected[cascadeID] = entry
	}
	p.nextPrompt.mu.Unlock()

	running := *details
	running.Status = "CASCADE_RUN_STATUS_RUNNING"
	if runSugs, runSrc := p.ResolveOrScheduleNextPrompt(cascadeID, &running, nil, true); len(runSugs) != 0 || runSrc != "" {
		t.Fatalf("expected running state to suppress injected suggestions, got %#v (%q)", runSugs, runSrc)
	}
	if staleSugs, staleSrc := p.ResolveOrScheduleNextPrompt(cascadeID, details, nil, false); len(staleSugs) != 0 || staleSrc != "" {
		t.Fatalf("expected previous turn injected suggestions to be cleared after RUNNING, got %#v (%q)", staleSugs, staleSrc)
	}
}

func TestResolveOrScheduleNextPrompt_PullsFromLocalAgyPlusBridge(t *testing.T) {
	const testToken = "agy_plus_test_token_1234567890"
	const cascadeID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/predict" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+testToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("conversationId") != cascadeID {
			http.Error(w, "bad cascadeId", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"conversationId": cascadeID,
			"suggestions":    []string{"按方案 A 直接做", "先只看架构图再定", "跑完测试再提交"},
		})
	}))
	defer srv.Close()

	parsedURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(parsedURL.Port())
	if err != nil {
		t.Fatal(err)
	}

	infoPath := filepath.Join(t.TempDir(), "predict-http.json")
	infoRaw, _ := json.Marshal(agyPlusPredictInfo{
		Port:      port,
		PID:       os.Getpid(),
		Token:     testToken,
		UpdatedAt: time.Now().UnixMilli(),
	})
	if err := os.WriteFile(infoPath, infoRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	origOverride := agyPlusPredictInfoPathOverride
	agyPlusPredictInfoPathOverride = infoPath
	defer func() { agyPlusPredictInfoPathOverride = origOverride }()

	t.Setenv("MULTIGRAVITY_DATA_DIR", t.TempDir())
	p := NewProxy(inspector.NewInspector(time.Second))
	details := &TrajectoryDetails{
		CascadeID:  cascadeID,
		Status:     "CASCADE_RUN_STATUS_IDLE",
		TotalSteps: 6,
		AllMessages: []CascadeMessageItem{
			{ID: "u1", Role: "user", Text: "看看怎么改最稳妥"},
			{ID: "a1", Role: "agent", Text: "推荐方案 A，改完后可以顺手跑全套单测。"},
		},
	}

	// First call schedules async pull from local agy-plus bridge even when NextPromptEnabled=false.
	p.ResolveOrScheduleNextPrompt(cascadeID, details, nil, true)

	deadline := time.Now().Add(2 * time.Second)
	var sugs []string
	var src string
	for time.Now().Before(deadline) {
		sugs, src = p.ResolveOrScheduleNextPrompt(cascadeID, details, nil, false)
		if len(sugs) > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	if src != SuggestionSourcePredicted {
		t.Fatalf("source=%q want=%q", src, SuggestionSourcePredicted)
	}
	if len(sugs) != 3 || sugs[0] != "按方案 A 直接做" || sugs[2] != "跑完测试再提交" {
		t.Fatalf("unexpected fetched suggestions: %#v", sugs)
	}
	if sig := p.nextPromptSignature(cascadeID); sig == "" {
		t.Fatal("expected non-empty nextPromptSignature after agy-plus pull cached")
	}
}

func TestIsNextPromptAvailable_ExplicitDirectMT(t *testing.T) {
	t.Setenv("MULTIGRAVITY_DATA_DIR", t.TempDir())
	p := NewProxy(inspector.NewInspector(time.Second))

	modeOpenAI := AIAssistEngineOpenAI
	baseURL := "http://127.0.0.1:9189/v1"
	key := "sk-test-hymt-1234567890"

	// Explicit direct_mt translation protocol on primary engine must also disable Next-Prompt LLM calls.
	genModel := "custom-local-model"
	protoDirect := "direct_mt"
	if _, err := p.aiAssistPrefs.Update(AIAssistPrefsPatch{
		EngineMode:          &modeOpenAI,
		CustomBaseURL:       &baseURL,
		CustomModel:         &genModel,
		CustomAPIKey:        &key,
		TranslationProtocol: &protoDirect,
	}); err != nil {
		t.Fatalf("update direct_mt prefs: %v", err)
	}
	if p.IsNextPromptAvailable() {
		t.Fatal("expected IsNextPromptAvailable=false when TranslationProtocol=direct_mt")
	}

	// General chat model with default protocol must remain available.
	chatModel := "deepseek-chat"
	protoAuto := ""
	if _, err := p.aiAssistPrefs.Update(AIAssistPrefsPatch{
		EngineMode:          &modeOpenAI,
		CustomBaseURL:       &baseURL,
		CustomModel:         &chatModel,
		CustomAPIKey:        &key,
		TranslationProtocol: &protoAuto,
	}); err != nil {
		t.Fatalf("update chat prefs: %v", err)
	}
	if !p.IsNextPromptAvailable() {
		t.Fatal("expected IsNextPromptAvailable=true for general chat model deepseek-chat")
	}
}

func TestIsNextPromptSessionStale_24HourWindow(t *testing.T) {
	makeRaw := func(age time.Duration) *upstreamTrajectoryResp {
		var step TrajectoryStep
		step.Metadata.CompletedAt = time.Now().Add(-age).UTC().Format(time.RFC3339)
		r := &upstreamTrajectoryResp{}
		r.Trajectory.Steps = []TrajectoryStep{step}
		return r
	}
	if isNextPromptSessionStale(makeRaw(2 * time.Hour)) {
		t.Fatal("expected 2h-old session to stay eligible within 24h stale cutoff")
	}
	if !isNextPromptSessionStale(makeRaw(25 * time.Hour)) {
		t.Fatal("expected 25h-old session to be marked stale beyond 24h cutoff")
	}
}

func TestSanitizeInjectedSuggestions(t *testing.T) {
	cleaned := sanitizeInjectedSuggestions([]string{
		"已经结束 輼\uFFFDWà輼_Wà_Wà_Wà_Wà_Wà",
		"Confirmed recent user goals:",
		"直接落地并跑单测",
		"先看下 diff 再提交",
	})
	if len(cleaned) != 2 || cleaned[0] != "直接落地并跑单测" || cleaned[1] != "先看下 diff 再提交" {
		t.Fatalf("sanitizeInjectedSuggestions failed to strip garbled items: %#v", cleaned)
	}
}

func TestHandleAIAssistNextPromptInject_StaleTurnEvictionAndExplicitClear(t *testing.T) {
	origOverride := agyPlusPredictInfoPathOverride
	agyPlusPredictInfoPathOverride = filepath.Join(t.TempDir(), "nonexistent.json")
	defer func() { agyPlusPredictInfoPathOverride = origOverride }()

	t.Setenv("MULTIGRAVITY_DATA_DIR", t.TempDir())
	p := NewProxy(inspector.NewInspector(time.Second))
	cascadeID := "300915a7-7386-4711-9a29-5939f3642499"

	// 1. Mid-turn suggestions injected while background pytest was running
	injBody := `{"cascadeId":"` + cascadeID + `","suggestions":["跑完直接提交并推双端","看下现在跑到哪了"],"source":"predicted"}`
	req := httptest.NewRequest(http.MethodPost, "/gateway/ai-assist/next-prompt/inject", strings.NewReader(injBody))
	rec := httptest.NewRecorder()
	p.HandleAIAssistNextPromptInject(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("inject status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Simulate injection having happened 2 minutes ago; conversation completed a newer turn 1 minute ago
	// without phone ever polling during RUNNING.
	injectedAt := time.Now().Add(-2 * time.Minute)
	p.nextPrompt.mu.Lock()
	entry := p.nextPrompt.injected[cascadeID]
	entry.UpdatedAt = injectedAt
	p.nextPrompt.injected[cascadeID] = entry
	p.nextPrompt.mu.Unlock()

	var newerStep TrajectoryStep
	newerStep.Metadata.CompletedAt = time.Now().Add(-1 * time.Minute).UTC().Format(time.RFC3339)
	newerDetails := &TrajectoryDetails{
		CascadeID:  cascadeID,
		Status:     "CASCADE_RUN_STATUS_IDLE",
		TotalSteps: 48,
		Steps:      []TrajectoryStep{newerStep},
		AllMessages: []CascadeMessageItem{
			{ID: "u1", Role: "user", Text: "收尾推仓"},
			{ID: "a2", Role: "agent", Text: "已经推完双端了，今晚先歇着还是顺手给 NAS 滚一版？"},
		},
	}
	if sugs, src := p.ResolveOrScheduleNextPrompt(cascadeID, newerDetails, nil, false); len(sugs) != 0 || src != "" {
		t.Fatalf("expected stale injection from earlier step to be evicted, got %#v (%q)", sugs, src)
	}

	// 2. BoundTurnKey eviction when turn advances even without step timestamps
	req2 := httptest.NewRequest(http.MethodPost, "/gateway/ai-assist/next-prompt/inject", strings.NewReader(injBody))
	rec2 := httptest.NewRecorder()
	p.HandleAIAssistNextPromptInject(rec2, req2)
	turn1 := &TrajectoryDetails{
		CascadeID:  cascadeID,
		Status:     "CASCADE_RUN_STATUS_IDLE",
		TotalSteps: 10,
		AllMessages: []CascadeMessageItem{
			{ID: "u1", Role: "user", Text: "跑测试"},
			{ID: "a1", Role: "agent", Text: "后台正在跑测试"},
		},
	}
	if sugs, _ := p.ResolveOrScheduleNextPrompt(cascadeID, turn1, nil, false); len(sugs) != 2 {
		t.Fatalf("expected bound turn1 suggestions, got %#v", sugs)
	}
	turn2 := &TrajectoryDetails{
		CascadeID:  cascadeID,
		Status:     "CASCADE_RUN_STATUS_IDLE",
		TotalSteps: 14,
		AllMessages: []CascadeMessageItem{
			{ID: "u1", Role: "user", Text: "跑测试"},
			{ID: "a2", Role: "agent", Text: "测试跑完已推双端"},
		},
	}
	if sugs, src := p.ResolveOrScheduleNextPrompt(cascadeID, turn2, nil, false); len(sugs) != 0 || src != "" {
		t.Fatalf("expected BoundTurnKey mismatch to evict stale injection, got %#v (%q)", sugs, src)
	}

	// 3. Explicit clear via POST with suggestions=[] and clear=true evicts injected cache
	req3 := httptest.NewRequest(http.MethodPost, "/gateway/ai-assist/next-prompt/inject", strings.NewReader(injBody))
	rec3 := httptest.NewRecorder()
	p.HandleAIAssistNextPromptInject(rec3, req3)
	clearBody := `{"cascadeId":"` + cascadeID + `","suggestions":[],"clear":true,"source":"predicted"}`
	reqClear := httptest.NewRequest(http.MethodPost, "/gateway/ai-assist/next-prompt/inject", strings.NewReader(clearBody))
	recClear := httptest.NewRecorder()
	p.HandleAIAssistNextPromptInject(recClear, reqClear)
	if recClear.Code != http.StatusOK {
		t.Fatalf("clear status=%d body=%s", recClear.Code, recClear.Body.String())
	}
	if sugs, src := p.ResolveOrScheduleNextPrompt(cascadeID, turn1, nil, false); len(sugs) != 0 || src != "" {
		t.Fatalf("expected explicit clear to remove injected suggestions, got %#v (%q)", sugs, src)
	}
}

func TestResolveOrScheduleNextPrompt_AgyPlusResolvedEmptyCachesAbstained(t *testing.T) {
	const testToken = "agy_plus_quiet_token_1234567890"
	const cascadeID = "bbbbbbbb-cccc-dddd-eeee-ffffffffffff"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"conversationId": cascadeID,
			"suggestions":    []string{},
			"refinePending":  false,
			"resolved":       true,
		})
	}))
	defer srv.Close()

	parsedURL, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(parsedURL.Port())
	infoPath := filepath.Join(t.TempDir(), "predict-http.json")
	infoRaw, _ := json.Marshal(agyPlusPredictInfo{
		Port:      port,
		PID:       os.Getpid(),
		Token:     testToken,
		UpdatedAt: time.Now().UnixMilli(),
	})
	if err := os.WriteFile(infoPath, infoRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	origOverride := agyPlusPredictInfoPathOverride
	agyPlusPredictInfoPathOverride = infoPath
	defer func() { agyPlusPredictInfoPathOverride = origOverride }()

	t.Setenv("MULTIGRAVITY_DATA_DIR", t.TempDir())
	p := NewProxy(inspector.NewInspector(time.Second))
	details := &TrajectoryDetails{
		CascadeID:  cascadeID,
		Status:     "CASCADE_RUN_STATUS_IDLE",
		TotalSteps: 4,
		AllMessages: []CascadeMessageItem{
			{ID: "u1", Role: "user", Text: "收官了"},
			{ID: "a1", Role: "agent", Text: "全部改完推双端了，公子早点歇着。"},
		},
	}

	turnKey := computeNextPromptTurnKey(details)
	p.ResolveOrScheduleNextPrompt(cascadeID, details, nil, true)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if entry, ok := p.nextPrompt.get(cascadeID, turnKey); ok {
			if !entry.Abstained || !entry.External {
				t.Fatalf("expected Abstained=true External=true, got %+v", entry)
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for agy-plus resolved-quiet cache entry")
}
