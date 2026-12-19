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

func TestIsNextPromptAvailable_SkipsTranslationOnlyModels(t *testing.T) {
	t.Setenv("MULTIGRAVITY_DATA_DIR", t.TempDir())
	p := NewProxy(inspector.NewInspector(time.Second))

	modeOpenAI := AIAssistEngineOpenAI
	baseURL := "http://127.0.0.1:9189/v1"
	key := "sk-test-hymt-1234567890"

	for _, mtModel := range []string{"hy-mt2-dev", "hy-mt2-general", "tencent/hy-mt2-1.8b", "opus-mt-en-zh", "nllb-200-distilled-600M"} {
		m := mtModel
		if _, err := p.aiAssistPrefs.Update(AIAssistPrefsPatch{
			EngineMode:    &modeOpenAI,
			CustomBaseURL: &baseURL,
			CustomModel:   &m,
			CustomAPIKey:  &key,
		}); err != nil {
			t.Fatalf("update prefs (%s): %v", mtModel, err)
		}
		if !p.IsAIAssistAvailable() {
			t.Fatalf("expected IsAIAssistAvailable=true for %s", mtModel)
		}
		if p.IsNextPromptAvailable() {
			t.Fatalf("expected IsNextPromptAvailable=false for translation-only model %s", mtModel)
		}
	}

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

func TestSanitizeNextPromptSuggestion_RejectsGarbledAndPromptLeak(t *testing.T) {
	badCases := []struct {
		name string
		raw  string
	}{
		{name: "real_hymt_mojibake_with_fffd", raw: "已经结束 輼\uFFFDWà輼_澼聼蠺蠼込込聼込螠迠輠輠貼澼聼込螠Wà\uFFFD\uFFFD_请_请_Wà_Wà_Wà_Wà_Wà_Wà__F)@W."},
		{name: "real_hymt_mojibake_no_fffd", raw: "已经结束 輼Wà輼_澼聼蠺蠼込込聼込螠迠輠輠貼澼聼込螠Wà_请_请_Wà_Wà_Wà_Wà_Wà_Wà__F)@W."},
		{name: "real_hymt_rare_plane", raw: "🠠➠à𞠠𞠠⾠𞠶𸠤𸠾⾼ 聼澠荼 聼辻迮込_辯𻓾澼ÝÞ𸠤𸠤𸮠蠮☠"},
		{name: "real_hymt_token_collapse", raw: "T@T@BT@@BT@@BT@@BT@@BT@_L.T@BT@@BT@@BT@@BT@"},
		{name: "prompt_leak_goals", raw: "Confirmed recent user goals:"},
		{name: "prompt_leak_trimmed", raw: "Earlier trimmed turns:"},
		{name: "prompt_leak_tag", raw: "[TOOL_SUMMARY] run tests"},
		{name: "control_char", raw: "跑一下测试\x00确认"},
	}
	for _, tc := range badCases {
		if got, reason := sanitizeNextPromptSuggestionWithReason(tc.raw, nextPromptChecklist{}); got != "" || reason == "" {
			t.Errorf("%s: expected rejected, got=%q reason=%q", tc.name, got, reason)
		}
	}

	goodCases := []string{
		"直接落地并跑单测",
		"检查 internal/proxy/next_prompt.go 的 diff",
		"确认下 v1.3.8 (113) 打包好了没",
		"Vérifie les tests unitaires après déploiement",
		"把 café 页面样式调一下",
		"把端口改成 10000000 试试",
		"テストを実行して確認して",
	}
	for _, good := range goodCases {
		if got, reason := sanitizeNextPromptSuggestionWithReason(good, nextPromptChecklist{}); got != good {
			t.Errorf("good case %q rejected: got=%q reason=%q", good, got, reason)
		}
	}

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
