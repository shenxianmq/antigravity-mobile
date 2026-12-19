package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func setupSmartRouteTestProxy(t *testing.T, now time.Time) (*Proxy, string, string, string) {
	t.Helper()
	resetLiveModels(t)
	dataDir := t.TempDir()
	t.Setenv("MULTIGRAVITY_DATA_DIR", dataDir)
	t.Setenv("MGY_AI_TITLE_TRANSLATE", "")
	t.Setenv("MGY_AI_NEXT_PROMPT", "")
	invalidateConversationOverridesCache()

	wsRoot := t.TempDir()
	iosDir := filepath.Join(wsRoot, "ios-client")
	goDir := filepath.Join(wsRoot, "go-gateway")
	hiddenDir := filepath.Join(wsRoot, "stealth-lab")
	for _, d := range []string{iosDir, goDir, hiddenDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// Write safe README.md plus forbidden .env and external symlink to verify strict read boundaries.
	if err := os.WriteFile(filepath.Join(iosDir, "README.md"), []byte("# iOS Client\nSwiftUI mobile app with Dynamic Island, Live Activity, and pull-to-refresh list."), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(iosDir, ".env"), []byte("SUPER_SECRET_ENV_VALUE=never_read_me_991122"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideSecret := filepath.Join(wsRoot, "outside_secret.txt")
	_ = os.WriteFile(outsideSecret, []byte("OUTSIDE_SYMLINK_SECRET_887766"), 0o600)
	_ = os.Symlink(outsideSecret, filepath.Join(iosDir, "AGENTS.md"))

	if err := os.WriteFile(filepath.Join(goDir, "README.md"), []byte("# Go Gateway\nStateless HTTP/WebSocket RPC gateway, E2EE tunnel, and routing engine."), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hiddenDir, "README.md"), []byte("# Stealth Lab\nConfidential internal workspace."), 0o644); err != nil {
		t.Fatal(err)
	}

	// Hide stealth-lab workspace
	if _, err := saveHiddenWorkspace(HiddenWorkspaceEntry{
		ProjectID: "proj-hidden",
		URI:       filePathToURI(hiddenDir),
		Path:      hiddenDir,
		Name:      "stealth-lab",
	}); err != nil {
		t.Fatalf("saveHiddenWorkspace: %v", err)
	}

	p := NewProxy(nil)
	p.smartRoute.nowFn = func() time.Time { return now }
	lastAct1 := now.Add(-20 * time.Minute)
	lastAct2 := now.Add(-2 * time.Hour)
	lastActHidden := now.Add(-10 * time.Minute)
	p.smartRoute.projectsHook = func() ([]ProjectItem, error) {
		return []ProjectItem{
			{
				ID:           "proj-ios",
				Name:         "ios-client",
				Alias:        "iOS 客户端",
				URI:          filePathToURI(iosDir),
				Path:         iosDir,
				IsWorkspace:  true,
				SessionCount: 8,
				LastActive:   &lastAct1,
			},
			{
				ID:           "proj-go",
				Name:         "go-gateway",
				URI:          filePathToURI(goDir),
				Path:         goDir,
				IsWorkspace:  true,
				SessionCount: 12,
				LastActive:   &lastAct2,
			},
			{
				ID:           "proj-hidden",
				Name:         "stealth-lab",
				URI:          filePathToURI(hiddenDir),
				Path:         hiddenDir,
				IsWorkspace:  true,
				SessionCount: 3,
				LastActive:   &lastActHidden,
			},
		}, nil
	}

	return p, iosDir, goDir, hiddenDir
}

func injectSmartRouteTestSummaries(t *testing.T, p *Proxy, summaries map[string]map[string]interface{}) {
	t.Helper()
	raw, err := json.Marshal(map[string]interface{}{
		"trajectorySummaries": summaries,
	})
	if err != nil {
		t.Fatalf("marshal test summaries: %v", err)
	}
	p.allTrajectories.mu.Lock()
	p.allTrajectories.body = raw
	p.allTrajectories.fetchedAt = time.Now()
	p.allTrajectories.gen++
	p.allTrajectories.mu.Unlock()
	p.invalidateSmartRouteCache()
}

func TestSmartRoute_AntiHallucinationAndFallback(t *testing.T) {
	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	p, iosDir, _, _ := setupSmartRouteTestProxy(t, now)

	injectSmartRouteTestSummaries(t, p, map[string]map[string]interface{}{
		"casc-healthy-ios": {
			"summary":          "优化 iOS 会话列表下拉刷新帧率",
			"annotations":      map[string]interface{}{"title": "优化 iOS 会话列表下拉刷新帧率"},
			"status":           "CASCADE_RUN_STATUS_IDLE",
			"stepCount":        6,
			"lastModifiedTime": now.Add(-45 * time.Minute).Format(time.RFC3339),
			"trajectoryMetadata": map[string]interface{}{
				"projectId":     "proj-ios",
				"workspaceUris": []string{filePathToURI(iosDir)},
			},
		},
	})

	// Case 1: All candidates returned by model are hallucinated -> must reject all and degrade safely.
	p.lsModelResponseHook = func(ctx context.Context, prompt, modelEnum string) (string, error) {
		return `{"candidates":[
			{"action":"create_in_workspace","projectId":"proj-hallucinated-999","workspaceUri":"file:///nonexistent/ghost","confidence":0.96,"reason":"幻觉工作区"},
			{"action":"continue_conversation","targetCascadeId":"casc-fake-phantom-001","confidence":0.92,"reason":"幻觉老对话"},
			{"action":"create_in_workspace","projectId":"proj-ios","workspaceUri":"file:///wrong/conflicting/uri","confidence":0.89,"reason":"URI 与 ProjectID 冲突"}
		]}`, nil
	}

	body := `{"prompt":"修复 iOS 客户端下拉刷新动画卡顿","lang":"zh"}`
	req := httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(body))
	rec := httptest.NewRecorder()
	p.HandleSmartRoute(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var resp SmartRouteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !resp.Degraded || resp.DegradedReason != "hallucination_rejected" {
		t.Fatalf("expected degraded=true with hallucination_rejected, got degraded=%v reason=%q", resp.Degraded, resp.DegradedReason)
	}
	if resp.Mode != SmartRouteModeDisambiguate10S || resp.CountdownSec != 5 {
		t.Fatalf("expected degraded mode=disambiguate_10s/5s, got mode=%q sec=%d", resp.Mode, resp.CountdownSec)
	}
	for _, c := range resp.Candidates {
		if c.ProjectID == "proj-hallucinated-999" || c.TargetCascadeID == "casc-fake-phantom-001" || c.ProjectID == "proj-hidden" {
			t.Fatalf("hallucinated or hidden candidate leaked into response: %+v", c)
		}
	}
	if len(resp.Candidates) == 0 || resp.Candidates[0].ProjectID != "proj-ios" {
		t.Fatalf("expected deterministic fallback to rank proj-ios #1, got %+v", resp.Candidates)
	}

	// Case 2: Partial hallucination + valid high-confidence candidate -> drop hallucinated #1, keep valid #2 with authoritative metadata.
	p.lsModelResponseHook = func(ctx context.Context, prompt, modelEnum string) (string, error) {
		return "```json\n" + `{"candidates":[
			{"action":"continue_conversation","targetCascadeId":"casc-does-not-exist","confidence":0.98,"reason":"编造会话"},
			{"action":"continue_conversation","targetCascadeId":"casc-healthy-ios","workspaceUri":"file:///tampered/by/llm","confidence":0.91,"reason":"续接下拉刷新优化"}
		]}` + "\n```", nil
	}

	req2 := httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(body))
	rec2 := httptest.NewRecorder()
	p.HandleSmartRoute(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("case 2 status = %d: %s", rec2.Code, rec2.Body.String())
	}
	var resp2 SmartRouteResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("unmarshal case 2: %v", err)
	}
	if resp2.Degraded {
		t.Fatalf("expected non-degraded when valid candidate survives, got %+v", resp2)
	}
	if resp2.Mode != SmartRouteModeAuto3S || resp2.CountdownSec != 2 {
		t.Fatalf("expected auto_3s/2s for single surviving 0.91 candidate, got mode=%q sec=%d", resp2.Mode, resp2.CountdownSec)
	}
	if len(resp2.Candidates) != 1 {
		t.Fatalf("expected 1 surviving candidate, got %+v", resp2.Candidates)
	}
	top := resp2.Candidates[0]
	if top.TargetCascadeID != "casc-healthy-ios" || top.ProjectID != "proj-ios" || top.WorkspaceURI != normalizeURI(filePathToURI(iosDir)) {
		t.Fatalf("expected authoritative workspace metadata on continue candidate, got %+v", top)
	}
}

func TestSmartRoute_HealthAndHiddenWorkspaceGating(t *testing.T) {
	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	p, iosDir, goDir, hiddenDir := setupSmartRouteTestProxy(t, now)

	// Move casc-moved-to-hidden from proj-go into proj-hidden via cascade_move override!
	if _, err := setConversationWorkspaceOverrides([]string{"casc-moved-to-hidden"}, "proj-hidden", false); err != nil {
		t.Fatalf("setConversationWorkspaceOverrides: %v", err)
	}

	recentISO := now.Add(-30 * time.Minute).Format(time.RFC3339)
	staleISO := now.Add(-30 * 24 * time.Hour).Format(time.RFC3339)

	injectSmartRouteTestSummaries(t, p, map[string]map[string]interface{}{
		"casc-healthy": {
			"summary":          "重构 Go Gateway WebSocket 心跳",
			"annotations":      map[string]interface{}{"title": "重构 Go Gateway WebSocket 心跳"},
			"status":           "CASCADE_RUN_STATUS_IDLE",
			"stepCount":        10,
			"lastModifiedTime": recentISO,
			"trajectoryMetadata": map[string]interface{}{
				"projectId":     "proj-go",
				"workspaceUris": []string{filePathToURI(goDir)},
			},
		},
		"casc-archived": {
			"summary":          "已归档老会话",
			"annotations":      map[string]interface{}{"title": "已归档老会话", "archived": true},
			"status":           "CASCADE_RUN_STATUS_IDLE",
			"stepCount":        5,
			"lastModifiedTime": recentISO,
			"trajectoryMetadata": map[string]interface{}{
				"projectId": "proj-go",
			},
		},
		"casc-subagent": {
			"summary":          "子代理调研会话",
			"annotations":      map[string]interface{}{"title": "子代理调研会话"},
			"status":           "CASCADE_RUN_STATUS_IDLE",
			"stepCount":        4,
			"lastModifiedTime": recentISO,
			"trajectoryMetadata": map[string]interface{}{
				"projectId":            "proj-go",
				"parentConversationId": "casc-healthy",
			},
		},
		"casc-zero-step": {
			"summary":          "空白零步占位",
			"annotations":      map[string]interface{}{"title": "空白零步占位"},
			"status":           "CASCADE_RUN_STATUS_IDLE",
			"stepCount":        0,
			"lastModifiedTime": recentISO,
			"trajectoryMetadata": map[string]interface{}{
				"projectId": "proj-go",
			},
		},
		"casc-running": {
			"summary":          "正在执行编译任务",
			"annotations":      map[string]interface{}{"title": "正在执行编译任务"},
			"status":           "CASCADE_RUN_STATUS_RUNNING",
			"stepCount":        8,
			"lastModifiedTime": recentISO,
			"trajectoryMetadata": map[string]interface{}{
				"projectId": "proj-go",
			},
		},
		"casc-waiting": {
			"summary":          "等待命令审批",
			"annotations":      map[string]interface{}{"title": "等待命令审批"},
			"status":           "CASCADE_RUN_STATUS_IDLE",
			"needsInput":       true,
			"stepCount":        7,
			"lastModifiedTime": recentISO,
			"trajectoryMetadata": map[string]interface{}{
				"projectId": "proj-go",
			},
		},
		"casc-error": {
			"summary":          "执行异常中断",
			"annotations":      map[string]interface{}{"title": "执行异常中断"},
			"status":           "CASCADE_RUN_STATUS_IDLE",
			"hasError":         true,
			"stepCount":        3,
			"lastModifiedTime": recentISO,
			"trajectoryMetadata": map[string]interface{}{
				"projectId": "proj-ios",
				"workspaceUris": []string{filePathToURI(iosDir)},
			},
		},
		"casc-hidden-ws": {
			"summary":          "隐藏工作区机密会话",
			"annotations":      map[string]interface{}{"title": "隐藏工作区机密会话"},
			"status":           "CASCADE_RUN_STATUS_IDLE",
			"stepCount":        6,
			"lastModifiedTime": recentISO,
			"trajectoryMetadata": map[string]interface{}{
				"projectId":     "proj-hidden",
				"workspaceUris": []string{filePathToURI(hiddenDir)},
			},
		},
		"casc-moved-to-hidden": {
			"summary":          "被移动到隐藏工作区的会话",
			"annotations":      map[string]interface{}{"title": "被移动到隐藏工作区的会话"},
			"status":           "CASCADE_RUN_STATUS_IDLE",
			"stepCount":        6,
			"lastModifiedTime": recentISO,
			"trajectoryMetadata": map[string]interface{}{
				"projectId": "proj-go",
			},
		},
		"casc-stale": {
			"summary":          "三十天前的陈年旧账",
			"annotations":      map[string]interface{}{"title": "三十天前的陈年旧账"},
			"status":           "CASCADE_RUN_STATUS_IDLE",
			"stepCount":        9,
			"lastModifiedTime": staleISO,
			"trajectoryMetadata": map[string]interface{}{
				"projectId": "proj-go",
			},
		},
	})

	var capturedLLMPrompt string
	p.lsModelResponseHook = func(ctx context.Context, prompt, modelEnum string) (string, error) {
		capturedLLMPrompt = prompt
		// Maliciously try returning every forbidden conversation & hidden workspace alongside one valid standalone option
		return `{"candidates":[
			{"action":"create_in_workspace","projectId":"proj-hidden","confidence":0.99,"reason":"hidden"},
			{"action":"continue_conversation","targetCascadeId":"casc-archived","confidence":0.98,"reason":"archived"},
			{"action":"continue_conversation","targetCascadeId":"casc-subagent","confidence":0.97,"reason":"subagent"},
			{"action":"continue_conversation","targetCascadeId":"casc-zero-step","confidence":0.96,"reason":"zero"},
			{"action":"continue_conversation","targetCascadeId":"casc-running","confidence":0.95,"reason":"running"},
			{"action":"continue_conversation","targetCascadeId":"casc-waiting","confidence":0.94,"reason":"waiting"},
			{"action":"continue_conversation","targetCascadeId":"casc-error","confidence":0.93,"reason":"error"},
			{"action":"continue_conversation","targetCascadeId":"casc-hidden-ws","confidence":0.92,"reason":"hidden-ws"},
			{"action":"continue_conversation","targetCascadeId":"casc-moved-to-hidden","confidence":0.91,"reason":"moved-hidden"},
			{"action":"continue_conversation","targetCascadeId":"casc-stale","confidence":0.90,"reason":"stale"},
			{"action":"create_standalone","projectId":"outside-of-project","confidence":0.85,"reason":"独立闲聊"}
		]}`, nil
	}

	req := httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(`{"prompt":"今晚做什么菜比较快手？","lang":"zh"}`))
	rec := httptest.NewRecorder()
	p.HandleSmartRoute(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}

	// 1. Verify forbidden secrets, symlinks, hidden workspaces, and blocked conversations NEVER even entered the LLM prompt!
	for _, forbiddenInPrompt := range []string{
		"never_read_me_991122",
		"OUTSIDE_SYMLINK_SECRET_887766",
		"proj-hidden",
		"stealth-lab",
		"casc-archived",
		"casc-subagent",
		"casc-zero-step",
		"casc-running",
		"casc-waiting",
		"casc-error",
		"casc-hidden-ws",
		"casc-moved-to-hidden",
		"casc-stale",
	} {
		if strings.Contains(capturedLLMPrompt, forbiddenInPrompt) {
			t.Fatalf("LLM prompt leaked forbidden token %q:\n%s", forbiddenInPrompt, capturedLLMPrompt)
		}
	}
	if !strings.Contains(capturedLLMPrompt, "casc-healthy") {
		t.Fatalf("expected healthy recent conversation casc-healthy in LLM prompt")
	}

	// 2. Verify response stripped every forbidden candidate and only kept create_standalone!
	var resp SmartRouteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Candidates) != 1 || resp.Candidates[0].Action != SmartRouteActionCreateStandalone || resp.Candidates[0].ProjectID != SmartRouteStandaloneProjectID {
		t.Fatalf("expected only create_standalone to survive validation, got %+v", resp.Candidates)
	}
	for _, wsOpt := range resp.Workspaces {
		if wsOpt.ProjectID == "proj-hidden" || strings.Contains(wsOpt.Name, "stealth-lab") {
			t.Fatalf("hidden workspace leaked into workspaces options: %+v", wsOpt)
		}
	}
}

func TestSmartRoute_RedactsSensitiveTokensBeforeInference(t *testing.T) {
	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	p, _, _, _ := setupSmartRouteTestProxy(t, now)

	var capturedPrompt string
	p.lsModelResponseHook = func(ctx context.Context, prompt, modelEnum string) (string, error) {
		capturedPrompt = prompt
		return `{"candidates":[{"action":"create_in_workspace","projectId":"proj-go","confidence":0.88,"reason":"网关鉴权排障"}]}`, nil
	}

	fakeBearer := "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"
	fakeSk := "sk-proj-abcdefghijklmnopqrstuvwxyz1234567890"
	fakeEmail := "security.engineer@corp-internal.example"

	payload, _ := json.Marshal(SmartRouteRequest{
		Prompt: fmt.Sprintf("排查网关报错，请求头带了 %s，密钥 %s，联系 %s", fakeBearer, fakeSk, fakeEmail),
		Attachments: []SmartRouteAttachmentHint{
			{Name: "dump_" + fakeEmail + ".log", MimeType: "text/plain"},
		},
		Lang: "zh",
	})
	req := httptest.NewRequest(http.MethodPost, "/gateway/smart-route", bytes.NewReader(payload))
	rec := httptest.NewRecorder()
	p.HandleSmartRoute(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}

	for _, secret := range []string{
		"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9",
		fakeSk,
		fakeEmail,
	} {
		if strings.Contains(capturedPrompt, secret) {
			t.Fatalf("unredacted secret %q leaked into inference prompt:\n%s", secret, capturedPrompt)
		}
	}
}

func TestSmartRoute_TimeoutDegradationAndEnginePriority(t *testing.T) {
	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	p, _, _, _ := setupSmartRouteTestProxy(t, now)

	// 0. CSRF check: untrusted Origin must return 403 Forbidden
	csrfReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:58900/gateway/smart-route", strings.NewReader(`{"prompt":"hi"}`))
	csrfReq.Host = "127.0.0.1:58900"
	csrfReq.Header.Set("Origin", "https://attacker.invalid")
	csrfRec := httptest.NewRecorder()
	p.HandleSmartRoute(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for untrusted origin, got %d", csrfRec.Code)
	}

	// 1. Unconfigured engine (no upstream port, no custom API, no hook) -> deterministic fallback
	p.lsModelResponseHook = nil
	req1 := httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(`{"prompt":"go-gateway E2EE tunnel 性能优化","lang":"zh"}`))
	rec1 := httptest.NewRecorder()
	p.HandleSmartRoute(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("unconfigured status = %d: %s", rec1.Code, rec1.Body.String())
	}
	var resp1 SmartRouteResponse
	_ = json.Unmarshal(rec1.Body.Bytes(), &resp1)
	if !resp1.Degraded || resp1.DegradedReason != "llm_unavailable" || resp1.Mode != SmartRouteModeDisambiguate10S {
		t.Fatalf("expected degraded llm_unavailable disambiguate_10s, got %+v", resp1)
	}
	if len(resp1.Candidates) == 0 || resp1.Candidates[0].ProjectID != "proj-go" {
		t.Fatalf("expected deterministic keyword match to rank proj-go #1, got %+v", resp1.Candidates)
	}

	// 2. LLM Timeout -> fast cancellation & deterministic fallback
	p.smartRoute.llmTimeout = 60 * time.Millisecond
	p.lsModelResponseHook = func(ctx context.Context, prompt, modelEnum string) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}
	req2 := httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(`{"prompt":"查看 iOS 客户端 Live Activity 逻辑","lang":"zh"}`))
	rec2 := httptest.NewRecorder()
	p.HandleSmartRoute(rec2, req2)
	var resp2 SmartRouteResponse
	_ = json.Unmarshal(rec2.Body.Bytes(), &resp2)
	if !resp2.Degraded || len(resp2.Candidates) == 0 || resp2.Candidates[0].ProjectID != "proj-ios" {
		t.Fatalf("expected timeout fallback to rank proj-ios #1, got %+v", resp2)
	}

	// 3. Ambiguous close scores from LLM -> disambiguate_10s (NOT auto_3s)
	p.smartRoute.llmTimeout = 2 * time.Second
	p.lsModelResponseHook = func(ctx context.Context, prompt, modelEnum string) (string, error) {
		return `{"candidates":[
			{"action":"create_in_workspace","projectId":"proj-ios","confidence":0.80,"reason":"可能涉及移动端"},
			{"action":"create_in_workspace","projectId":"proj-go","confidence":0.72,"reason":"也可能涉及网关接口"}
		]}`, nil
	}
	req3 := httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(`{"prompt":"修一下状态同步延迟","lang":"zh"}`))
	rec3 := httptest.NewRecorder()
	p.HandleSmartRoute(rec3, req3)
	var resp3 SmartRouteResponse
	_ = json.Unmarshal(rec3.Body.Bytes(), &resp3)
	if resp3.Degraded || resp3.Mode != SmartRouteModeDisambiguate10S || resp3.CountdownSec != 5 {
		t.Fatalf("expected ambiguous close scores (0.80 vs 0.72, margin < 0.15) to enter disambiguate_10s/5s, got %+v", resp3)
	}

	// 4. Independent Smart Route engine routing (v2 topology: primary AI Assist serves next_prompt & ai_assist;
	// Smart Translation has its own dedicated translate channel):
	// Default mode ("builtin") MUST route straight to built-in Hydrogen High (MODEL_PLACEHOLDER_M525)
	// and NEVER touch configured external translation or primary AI Assist endpoints, even on failure.
	var translateHits, mainHits, customHits, builtinHits atomic.Int32
	var seenModelEnums []string
	var seenMu sync.Mutex

	translateSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translateHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"candidates\":[{\"action\":\"create_in_workspace\",\"projectId\":\"proj-go\",\"confidence\":0.93,\"reason\":\"翻译通道不应被命中\"}]}"}}]}`))
	}))
	defer translateSrv.Close()

	mainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := mainHits.Add(1)
		if call == 2 {
			http.Error(w, "primary ai_assist temporarily down", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if call == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"candidates\":[{\"action\":\"create_in_workspace\",\"projectId\":\"proj-ios\",\"confidence\":0.92,\"reason\":\"NextPrompt 通道命中\"}]}"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"candidates\":[{\"action\":\"create_in_workspace\",\"projectId\":\"proj-go\",\"confidence\":0.93,\"reason\":\"主 AI Assist 通道命中\"}]}"}}]}`))
	}))
	defer mainSrv.Close()

	var customAuthHeader string
	customSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		customHits.Add(1)
		customAuthHeader = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"candidates\":[{\"action\":\"create_in_workspace\",\"projectId\":\"proj-go\",\"confidence\":0.91,\"reason\":\"独立自定义路由通道命中\"}]}"}}]}`))
	}))
	defer customSrv.Close()

	failPrimaryBuiltin := atomic.Bool{}
	failAllBuiltin := atomic.Bool{}
	p.lsModelResponseHook = func(ctx context.Context, prompt, modelEnum string) (string, error) {
		builtinHits.Add(1)
		seenMu.Lock()
		seenModelEnums = append(seenModelEnums, modelEnum)
		seenMu.Unlock()
		if failAllBuiltin.Load() {
			return "", fmt.Errorf("builtin upstream unavailable")
		}
		if failPrimaryBuiltin.Load() && modelEnum == "MODEL_PLACEHOLDER_M525" {
			return "", fmt.Errorf("primary hydrogen high overloaded")
		}
		return `{"candidates":[{"action":"create_standalone","projectId":"outside-of-project","confidence":0.89,"reason":"内置无状态通道命中"}]}`, nil
	}

	// Configure primary AI Assist (used by both next_prompt and ai_assist in v2) and dedicated Smart Translation channel
	modeOpenAI := "openai"
	mainURL := mainSrv.URL + "/v1"
	mainModel := "np-fast"
	mainKey := "sk-test-main-key-123456"
	trURL := translateSrv.URL + "/v1"
	trModel := "translation-tiny-1.8b"
	trKey := "sk-test-tr-key-123456"
	if _, err := p.aiAssistPrefs.Update(AIAssistPrefsPatch{
		EngineMode:             &modeOpenAI,
		CustomBaseURL:          &mainURL,
		CustomModel:            &mainModel,
		CustomAPIKey:           &mainKey,
		TranslateEngineMode:    &modeOpenAI,
		TranslateCustomBaseURL: &trURL,
		TranslateCustomModel:   &trModel,
		TranslateCustomAPIKey:  &trKey,
	}); err != nil {
		t.Fatalf("configure custom engines: %v", err)
	}

	// Call A: Default Smart Route -> goes directly to builtin Gemini 4 Hydrogen (High) (MODEL_PLACEHOLDER_M525)
	recA := httptest.NewRecorder()
	p.HandleSmartRoute(recA, httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(`{"prompt":"今天天气不错聊聊架构设计"}`)))
	var respA SmartRouteResponse
	_ = json.Unmarshal(recA.Body.Bytes(), &respA)
	if respA.Engine != "builtin:gemini-4-hydrogen-high" || mainHits.Load() != 0 || translateHits.Load() != 0 || builtinHits.Load() != 1 {
		t.Fatalf("expected default builtin:gemini-4-hydrogen-high with zero external hits, got engine=%q mainHits=%d translateHits=%d builtinHits=%d",
			respA.Engine, mainHits.Load(), translateHits.Load(), builtinHits.Load())
	}
	seenMu.Lock()
	firstEnum := seenModelEnums[0]
	seenMu.Unlock()
	if firstEnum != "MODEL_PLACEHOLDER_M525" {
		t.Fatalf("expected default built-in enum MODEL_PLACEHOLDER_M525, got %q", firstEnum)
	}

	// Call B: Primary Hydrogen High fails -> cascades to safe built-in fallback (NEVER external ai_assist / translation)
	failPrimaryBuiltin.Store(true)
	recB := httptest.NewRecorder()
	p.HandleSmartRoute(recB, httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(`{"prompt":"聊聊一般技术概念"}`)))
	var respB SmartRouteResponse
	_ = json.Unmarshal(recB.Body.Bytes(), &respB)
	if !strings.HasPrefix(respB.Engine, "builtin:") || respB.Engine == "builtin:gemini-4-hydrogen-high" || mainHits.Load() != 0 || translateHits.Load() != 0 {
		t.Fatalf("expected safe built-in fallback without touching external channels, got engine=%q mainHits=%d translateHits=%d",
			respB.Engine, mainHits.Load(), translateHits.Load())
	}

	// Call C: All built-in models fail -> degrades directly to deterministic_fallback (still zero hits on external channels!)
	failAllBuiltin.Store(true)
	recC := httptest.NewRecorder()
	p.HandleSmartRoute(recC, httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(`{"prompt":"排查 go-gateway 路由延迟"}`)))
	var respC SmartRouteResponse
	_ = json.Unmarshal(recC.Body.Bytes(), &respC)
	if !respC.Degraded || respC.Engine != "deterministic_fallback" || mainHits.Load() != 0 || translateHits.Load() != 0 {
		t.Fatalf("expected deterministic_fallback with zero hits on external channels, got degraded=%v engine=%q mainHits=%d translateHits=%d",
			respC.Degraded, respC.Engine, mainHits.Load(), translateHits.Load())
	}
	failPrimaryBuiltin.Store(false)
	failAllBuiltin.Store(false)

	// Call D: Explicit next_prompt override -> uses primary AI Assist first, falls back to safe built-in on 502 (never translation)
	saveRecNP := httptest.NewRecorder()
	p.HandleSmartRoutePrefs(saveRecNP, httptest.NewRequest(http.MethodPost, "/gateway/smart-route/prefs", strings.NewReader(`{"engineMode":"next_prompt"}`)))
	if saveRecNP.Code != http.StatusOK {
		t.Fatalf("set engineMode=next_prompt status=%d body=%s", saveRecNP.Code, saveRecNP.Body.String())
	}
	recD1 := httptest.NewRecorder()
	p.HandleSmartRoute(recD1, httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(`{"prompt":"修一下 iOS 客户端启动卡顿"}`)))
	var respD1 SmartRouteResponse
	_ = json.Unmarshal(recD1.Body.Bytes(), &respD1)
	if !strings.HasPrefix(respD1.Engine, "next_prompt:") || mainHits.Load() != 1 || translateHits.Load() != 0 {
		t.Fatalf("expected explicit next_prompt hit, got engine=%q mainHits=%d translateHits=%d", respD1.Engine, mainHits.Load(), translateHits.Load())
	}
	recD2 := httptest.NewRecorder()
	p.HandleSmartRoute(recD2, httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(`{"prompt":"通用问题测试回退"}`)))
	var respD2 SmartRouteResponse
	_ = json.Unmarshal(recD2.Body.Bytes(), &respD2)
	if !strings.HasPrefix(respD2.Engine, "builtin:") || mainHits.Load() != 2 || translateHits.Load() != 0 {
		t.Fatalf("expected next_prompt 502 to fall back to builtin without touching translation, got engine=%q mainHits=%d translateHits=%d", respD2.Engine, mainHits.Load(), translateHits.Load())
	}

	// Call E: Explicit ai_assist override -> uses main ai_assist endpoint
	saveRecAI := httptest.NewRecorder()
	p.HandleSmartRoutePrefs(saveRecAI, httptest.NewRequest(http.MethodPost, "/gateway/smart-route/prefs", strings.NewReader(`{"engineMode":"ai_assist"}`)))
	if saveRecAI.Code != http.StatusOK {
		t.Fatalf("set engineMode=ai_assist status=%d", saveRecAI.Code)
	}
	recE := httptest.NewRecorder()
	p.HandleSmartRoute(recE, httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(`{"prompt":"分析 go-gateway 日志"}`)))
	var respE SmartRouteResponse
	_ = json.Unmarshal(recE.Body.Bytes(), &respE)
	if !strings.HasPrefix(respE.Engine, "ai_assist:") || mainHits.Load() != 3 || translateHits.Load() != 0 {
		t.Fatalf("expected explicit ai_assist hit, got engine=%q mainHits=%d translateHits=%d", respE.Engine, mainHits.Load(), translateHits.Load())
	}

	// Call F: Explicit dedicated custom OpenAI endpoint + secret slot (without leaking raw key in GET prefs)
	customPayload := fmt.Sprintf(`{"engineMode":"openai","customBaseUrl":%q,"customModel":"router-custom-1","customApiKey":"sk-route-dedicated-99887766"}`, customSrv.URL+"/v1")
	saveRecCustom := httptest.NewRecorder()
	p.HandleSmartRoutePrefs(saveRecCustom, httptest.NewRequest(http.MethodPost, "/gateway/smart-route/prefs", strings.NewReader(customPayload)))
	if saveRecCustom.Code != http.StatusOK {
		t.Fatalf("set custom openai prefs status=%d body=%s", saveRecCustom.Code, saveRecCustom.Body.String())
	}
	if strings.Contains(saveRecCustom.Body.String(), "sk-route-dedicated-99887766") {
		t.Fatalf("raw custom API key leaked in prefs response: %s", saveRecCustom.Body.String())
	}
	recF := httptest.NewRecorder()
	p.HandleSmartRoute(recF, httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(`{"prompt":"分析 go-gateway 性能瓶颈"}`)))
	var respF SmartRouteResponse
	_ = json.Unmarshal(recF.Body.Bytes(), &respF)
	if !strings.HasPrefix(respF.Engine, "smart_route:openai:") || customHits.Load() != 1 || customAuthHeader != "Bearer sk-route-dedicated-99887766" {
		t.Fatalf("expected dedicated custom openai hit with saved bearer key, got engine=%q hits=%d auth=%q", respF.Engine, customHits.Load(), customAuthHeader)
	}
}

func TestSmartRoute_ConcurrentRequestsAndInvalidationRace(t *testing.T) {
	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	p, iosDir, _, _ := setupSmartRouteTestProxy(t, now)

	injectSmartRouteTestSummaries(t, p, map[string]map[string]interface{}{
		"casc-race-1": {
			"summary":          "iOS SwiftUI Scroll Perf",
			"annotations":      map[string]interface{}{"title": "iOS SwiftUI Scroll Perf"},
			"status":           "CASCADE_RUN_STATUS_IDLE",
			"stepCount":        4,
			"lastModifiedTime": now.Add(-15 * time.Minute).Format(time.RFC3339),
			"trajectoryMetadata": map[string]interface{}{
				"projectId":     "proj-ios",
				"workspaceUris": []string{filePathToURI(iosDir)},
			},
		},
	})

	p.lsModelResponseHook = func(ctx context.Context, prompt, modelEnum string) (string, error) {
		switch {
		case strings.Contains(prompt, "[ROUTE_IOS]"):
			return `{"candidates":[{"action":"create_in_workspace","projectId":"proj-ios","confidence":0.91,"reason":"iOS route"}]}`, nil
		case strings.Contains(prompt, "[ROUTE_GO]"):
			return `{"candidates":[{"action":"create_in_workspace","projectId":"proj-go","confidence":0.90,"reason":"Go route"}]}`, nil
		default:
			return `{"candidates":[{"action":"create_standalone","projectId":"outside-of-project","confidence":0.88,"reason":"Standalone route"}]}`, nil
		}
	}

	const workers = 24
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var marker, wantAction, wantPID string
			switch idx % 3 {
			case 0:
				marker, wantAction, wantPID = "[ROUTE_IOS]", SmartRouteActionCreateWorkspace, "proj-ios"
			case 1:
				marker, wantAction, wantPID = "[ROUTE_GO]", SmartRouteActionCreateWorkspace, "proj-go"
			default:
				marker, wantAction, wantPID = "[ROUTE_CHAT]", SmartRouteActionCreateStandalone, SmartRouteStandaloneProjectID
			}
			if idx%4 == 0 {
				p.invalidateProjectsCache()
			} else if idx%5 == 0 {
				p.invalidateSmartRouteCache()
			}
			body := fmt.Sprintf(`{"prompt":"%s worker-%d","lang":"en"}`, marker, idx)
			req := httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(body))
			rec := httptest.NewRecorder()
			p.HandleSmartRoute(rec, req)
			if rec.Code != http.StatusOK {
				errCh <- fmt.Errorf("worker %d status=%d", idx, rec.Code)
				return
			}
			var resp SmartRouteResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				errCh <- fmt.Errorf("worker %d decode: %w", idx, err)
				return
			}
			if len(resp.Candidates) == 0 || resp.Candidates[0].Action != wantAction || resp.Candidates[0].ProjectID != wantPID {
				errCh <- fmt.Errorf("worker %d cross-talk: want (%s,%s), got %+v", idx, wantAction, wantPID, resp.Candidates)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestSmartRoute_PrefsAndHistoryLifecycle(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	p, _, _, _ := setupSmartRouteTestProxy(t, now)

	// 1. Default prefs: hidden history folder, 2s auto countdown, 5s disambiguate countdown.
	getPrefsReq := httptest.NewRequest(http.MethodGet, "/gateway/smart-route/prefs", nil)
	getPrefsRec := httptest.NewRecorder()
	p.HandleSmartRoutePrefs(getPrefsRec, getPrefsReq)
	if getPrefsRec.Code != http.StatusOK {
		t.Fatalf("GET prefs status=%d body=%s", getPrefsRec.Code, getPrefsRec.Body.String())
	}
	var prefsResp struct {
		ShowHistoryFolder        bool `json:"showHistoryFolder"`
		AutoCountdownSec         int  `json:"autoCountdownSec"`
		DisambiguateCountdownSec int  `json:"disambiguateCountdownSec"`
	}
	if err := json.Unmarshal(getPrefsRec.Body.Bytes(), &prefsResp); err != nil {
		t.Fatal(err)
	}
	if prefsResp.ShowHistoryFolder || prefsResp.AutoCountdownSec != 2 || prefsResp.DisambiguateCountdownSec != 5 {
		t.Fatalf("unexpected default prefs: %+v", prefsResp)
	}

	// 2. Reject untrusted origin on POST prefs.
	csrfReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:58900/gateway/smart-route/prefs", strings.NewReader(`{"showHistoryFolder":true}`))
	csrfReq.Host = "127.0.0.1:58900"
	csrfReq.Header.Set("Origin", "https://evil.invalid")
	csrfRec := httptest.NewRecorder()
	p.HandleSmartRoutePrefs(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for untrusted origin on prefs, got %d", csrfRec.Code)
	}

	// 3. Save custom prefs (showHistoryFolder=true, autoCountdownSec=0 manual confirm, disambiguateCountdownSec=15).
	postPrefsReq := httptest.NewRequest(http.MethodPost, "/gateway/smart-route/prefs", strings.NewReader(`{"showHistoryFolder":true,"autoCountdownSec":0,"disambiguateCountdownSec":15}`))
	postPrefsRec := httptest.NewRecorder()
	p.HandleSmartRoutePrefs(postPrefsRec, postPrefsReq)
	if postPrefsRec.Code != http.StatusOK {
		t.Fatalf("POST prefs status=%d body=%s", postPrefsRec.Code, postPrefsRec.Body.String())
	}

	// 4. Run HandleSmartRoute with high-confidence result: must honor autoCountdownSec=0 and create history entry with routeId.
	p.lsModelResponseHook = func(ctx context.Context, prompt, modelEnum string) (string, error) {
		return `{"candidates":[{"action":"create_in_workspace","projectId":"proj-go","confidence":0.95,"reason":"Go 网关路由"}]}`, nil
	}
	routeReq := httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(`{"prompt":"优化 Go 网关连接池","lang":"zh"}`))
	routeRec := httptest.NewRecorder()
	p.HandleSmartRoute(routeRec, routeReq)
	if routeRec.Code != http.StatusOK {
		t.Fatalf("POST smart-route status=%d body=%s", routeRec.Code, routeRec.Body.String())
	}
	var routeResp SmartRouteResponse
	if err := json.Unmarshal(routeRec.Body.Bytes(), &routeResp); err != nil {
		t.Fatal(err)
	}
	if routeResp.RouteID == "" {
		t.Fatalf("expected non-empty routeId in smart-route response")
	}
	if routeResp.Mode != SmartRouteModeAuto3S || routeResp.CountdownSec != 0 {
		t.Fatalf("expected auto_3s with configured countdownSec=0, got mode=%q countdownSec=%d", routeResp.Mode, routeResp.CountdownSec)
	}

	// 5. Commit outcome to history and verify GET returns the updated record.
	commitBody := fmt.Sprintf(`{"routeId":%q,"status":"committed","outcome":"auto_committed","chosenAction":"create_in_workspace","chosenProjectId":"proj-go","chosenWorkspaceName":"go-gateway","chosenCascadeId":"casc-new-123","chosenTargetTitle":"优化 Go 网关连接池"}`, routeResp.RouteID)
	commitReq := httptest.NewRequest(http.MethodPost, "/gateway/smart-route/history", strings.NewReader(commitBody))
	commitRec := httptest.NewRecorder()
	p.HandleSmartRouteHistory(commitRec, commitReq)
	if commitRec.Code != http.StatusOK {
		t.Fatalf("POST history status=%d body=%s", commitRec.Code, commitRec.Body.String())
	}

	listReq := httptest.NewRequest(http.MethodGet, "/gateway/smart-route/history?limit=10", nil)
	listRec := httptest.NewRecorder()
	p.HandleSmartRouteHistory(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET history status=%d body=%s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Items []SmartRouteHistoryEntry `json:"items"`
		Prefs SmartRoutePrefs          `json:"prefs"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Items) != 1 || listResp.Items[0].ID != routeResp.RouteID || listResp.Items[0].ChosenCascadeID != "casc-new-123" || listResp.Items[0].Status != "committed" || listResp.Items[0].WorkspaceCount == 0 || listResp.Items[0].RawReply == "" {
		t.Fatalf("unexpected smart route history list: %+v", listResp.Items)
	}
	if !listResp.Prefs.ShowHistoryFolder || listResp.Prefs.AutoCountdownSec != 0 || listResp.Prefs.DisambiguateCountdownSec != 15 {
		t.Fatalf("unexpected persisted prefs in history response: %+v", listResp.Prefs)
	}

	// 6. Delete the history item and confirm list is empty.
	delReq := httptest.NewRequest(http.MethodDelete, "/gateway/smart-route/history?id="+routeResp.RouteID, nil)
	delRec := httptest.NewRecorder()
	p.HandleSmartRouteHistory(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE history status=%d body=%s", delRec.Code, delRec.Body.String())
	}
	listRec2 := httptest.NewRecorder()
	p.HandleSmartRouteHistory(listRec2, httptest.NewRequest(http.MethodGet, "/gateway/smart-route/history", nil))
	var listResp2 struct {
		Items []SmartRouteHistoryEntry `json:"items"`
	}
	_ = json.Unmarshal(listRec2.Body.Bytes(), &listResp2)
	if len(listResp2.Items) != 0 {
		t.Fatalf("expected empty history after delete, got %+v", listResp2.Items)
	}
}

func TestSmartRoute_ParentVsChildPathSpecificity(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	t.Setenv("MULTIGRAVITY_DATA_DIR", t.TempDir())
	invalidateConversationOverridesCache()

	root := t.TempDir()
	parentDir := filepath.Join(root, "projects-root")
	childAlpha := filepath.Join(parentDir, "alpha-wallet")
	childBeta := filepath.Join(parentDir, "beta-ledger")
	for _, d := range []string{parentDir, childAlpha, childBeta} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(parentDir, "README.md"), []byte("# Projects Root\nTop-level monorepo folder containing alpha-wallet and beta-ledger services."), 0o644)
	_ = os.WriteFile(filepath.Join(childAlpha, "README.md"), []byte("# Alpha Wallet\nMobile wallet checkout, payment callback retry, and QR scanner."), 0o644)
	_ = os.WriteFile(filepath.Join(childBeta, "README.md"), []byte("# Beta Ledger\nDouble-entry accounting ledger and daily reconciliation batch jobs."), 0o644)

	p := NewProxy(nil)
	p.smartRoute.nowFn = func() time.Time { return now }
	laParent := now.Add(-5 * time.Minute)
	laAlpha := now.Add(-15 * time.Minute)
	laBeta := now.Add(-25 * time.Minute)
	p.smartRoute.projectsHook = func() ([]ProjectItem, error) {
		return []ProjectItem{
			{ID: "proj-parent", Name: "projects-root", URI: filePathToURI(parentDir), Path: parentDir, IsWorkspace: true, SessionCount: 4, LastActive: &laParent},
			{ID: "proj-alpha", Name: "alpha-wallet", URI: filePathToURI(childAlpha), Path: childAlpha, IsWorkspace: true, SessionCount: 10, LastActive: &laAlpha},
			{ID: "proj-beta", Name: "beta-ledger", URI: filePathToURI(childBeta), Path: childBeta, IsWorkspace: true, SessionCount: 7, LastActive: &laBeta},
		}, nil
	}

	snap := p.buildSmartRouteIndex(context.Background(), "zh")
	parentProf := snap.ByProjectID["proj-parent"]
	if parentProf == nil || !parentProf.IsParentContainer || parentProf.ChildCount != 2 {
		t.Fatalf("expected proj-parent to be detected as parent container with 2 children, got %+v", parentProf)
	}

	// Prompt contains both parent folder segment and child repo name — legacy scorer hit 0.76 ceiling tie!
	cands := scoreSmartRouteDeterministic("修复 projects-root/alpha-wallet 的支付回调超时和 QR 扫码卡顿", nil, snap, "zh")
	if len(cands) < 2 {
		t.Fatalf("expected >=2 candidates, got %+v", cands)
	}
	if cands[0].ProjectID != "proj-alpha" {
		t.Fatalf("expected child workspace proj-alpha to rank #1 over parent container, got #1=%s (%.2f) #2=%s (%.2f)",
			cands[0].ProjectID, cands[0].Confidence, cands[1].ProjectID, cands[1].Confidence)
	}
	if cands[0].Confidence-cands[1].Confidence < 0.08 {
		t.Fatalf("expected decisive margin between child and parent (no 0.76 ceiling tie), got #1=%s(%.2f) #2=%s(%.2f)",
			cands[0].ProjectID, cands[0].Confidence, cands[1].ProjectID, cands[1].Confidence)
	}
}

func TestSmartRoute_StopwordIDFAndGenericAliasAntiPollution(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	t.Setenv("MULTIGRAVITY_DATA_DIR", t.TempDir())
	invalidateConversationOverridesCache()

	root := t.TempDir()
	billingDir := filepath.Join(root, "billing-engine")
	fillerDir := filepath.Join(root, "generic-notes")
	for _, d := range []string{billingDir, fillerDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(billingDir, "README.md"), []byte("# Billing Engine\n对账结算流水、发票校验与分账任务队列。"), 0o644)
	_ = os.WriteFile(filepath.Join(billingDir, "docker-compose.yml"), []byte("services:\n  web:\n    image: nginx\n  api:\n    image: node\n  billing-worker:\n    image: custom/billing\n"), 0o644)
	_ = os.WriteFile(filepath.Join(fillerDir, "README.md"), []byte("# 随手笔记\n我们这个系统现在可以帮你看一下如何实现处理这个问题，然后配置一下当前页面是否正常显示。"), 0o644)

	p := NewProxy(nil)
	p.smartRoute.nowFn = func() time.Time { return now }
	la1 := now.Add(-5 * time.Minute)
	la2 := now.Add(-30 * time.Minute)
	p.smartRoute.projectsHook = func() ([]ProjectItem, error) {
		return []ProjectItem{
			{ID: "proj-filler", Name: "generic-notes", URI: filePathToURI(fillerDir), Path: fillerDir, IsWorkspace: true, SessionCount: 2, LastActive: &la1},
			{ID: "proj-billing", Name: "billing-engine", URI: filePathToURI(billingDir), Path: billingDir, IsWorkspace: true, SessionCount: 9, LastActive: &la2},
		}, nil
	}

	snap := p.buildSmartRouteIndex(context.Background(), "zh")
	// Generic compose service names ("web", "api") MUST NOT be added to Aliases, while specific "billing-worker" should be kept.
	billingProf := snap.ByProjectID["proj-billing"]
	if billingProf == nil {
		t.Fatalf("missing proj-billing profile")
	}
	hasSpecificAlias := false
	for _, al := range billingProf.Aliases {
		low := strings.ToLower(al)
		if low == "web" || low == "api" {
			t.Fatalf("generic compose alias %q leaked into workspace aliases: %+v", al, billingProf.Aliases)
		}
		if low == "billing-worker" {
			hasSpecificAlias = true
		}
	}
	if !hasSpecificAlias {
		t.Fatalf("expected specific service alias billing-worker in %+v", billingProf.Aliases)
	}

	// 1. Heavy Chinese filler prompt + specific domain terms ("发票校验", "分账任务队列"):
	//    rare IDF domain tokens MUST clearly outrank Chinese filler workspace (legacy scorer ranked proj-filler above proj-billing!).
	cands := scoreSmartRouteDeterministic("帮我看一下我们这个系统现在如何实现处理这个问题，然后配置一下当前页面，重点排查发票校验与分账任务队列异常", nil, snap, "zh")
	billingConf, fillerConf := -1.0, -1.0
	for _, c := range cands {
		switch c.ProjectID {
		case "proj-billing":
			billingConf = c.Confidence
		case "proj-filler":
			fillerConf = c.Confidence
		}
	}
	if billingConf <= 0 || billingConf < fillerConf+0.12 {
		t.Fatalf("expected IDF-weighted proj-billing to decisively beat Chinese filler workspace proj-filler, got billing=%.2f filler=%.2f cands=%+v",
			billingConf, fillerConf, cands)
	}

	// 2. Specific service alias ("billing-worker") + domain terms MUST rank proj-billing #1 overall.
	candsDirect := scoreSmartRouteDeterministic("帮我看一下 billing-worker 的发票校验与分账任务队列异常", nil, snap, "zh")
	if len(candsDirect) == 0 || candsDirect[0].ProjectID != "proj-billing" {
		t.Fatalf("expected specific compose alias billing-worker to rank proj-billing #1, got %+v", candsDirect)
	}

	// 3. Generic words ("web", "api") from docker-compose MUST NOT falsely hijack a standalone question into proj-billing.
	candsGeneric := scoreSmartRouteDeterministic("帮我写一个通用的 web api 令牌桶速率限制算法示例", nil, snap, "zh")
	if len(candsGeneric) == 0 || candsGeneric[0].Action != SmartRouteActionCreateStandalone {
		t.Fatalf("expected generic web/api question to remain create_standalone, got %+v", candsGeneric)
	}
}

func TestSmartRoute_WideHybridRecallBeyond20Conversations(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	t.Setenv("MULTIGRAVITY_DATA_DIR", t.TempDir())
	invalidateConversationOverridesCache()

	root := t.TempDir()
	var projects []ProjectItem
	for i := 1; i <= 6; i++ {
		dir := filepath.Join(root, fmt.Sprintf("svc-repo-%d", i))
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, "README.md"), []byte(fmt.Sprintf("# Service Repo %d\nMicroservice component %d.", i, i)), 0o644)
		la := now.Add(-time.Duration(i*10) * time.Minute)
		projects = append(projects, ProjectItem{
			ID:           fmt.Sprintf("proj-ws%d", i),
			Name:         fmt.Sprintf("svc-repo-%d", i),
			URI:          filePathToURI(dir),
			Path:         dir,
			IsWorkspace:  true,
			SessionCount: 10,
			LastActive:   &la,
		})
	}

	p := NewProxy(nil)
	p.smartRoute.nowFn = func() time.Time { return now }
	p.smartRoute.projectsHook = func() ([]ProjectItem, error) { return projects, nil }

	// Build 42 healthy conversations; rank #38 (completely dropped by legacy 20-conv cutoff) holds the target topic!
	summaries := make(map[string]map[string]interface{}, 42)
	for i := 1; i <= 42; i++ {
		wsIdx := ((i - 1) % 5) + 1 // ws1..ws5
		title := fmt.Sprintf("常规维护任务 #%d", i)
		if i == 38 {
			wsIdx = 6
			title = "Kubernetes Ingress TLS 证书轮换排障"
		}
		cid := fmt.Sprintf("casc-pool-%02d", i)
		summaries[cid] = map[string]interface{}{
			"summary":          title,
			"annotations":      map[string]interface{}{"title": title},
			"status":           "CASCADE_RUN_STATUS_IDLE",
			"stepCount":        5,
			"lastModifiedTime": now.Add(-time.Duration(i*15) * time.Minute).Format(time.RFC3339),
			"trajectoryMetadata": map[string]interface{}{
				"projectId":     fmt.Sprintf("proj-ws%d", wsIdx),
				"workspaceUris": []string{projects[wsIdx-1].URI},
			},
		}
	}
	injectSmartRouteTestSummaries(t, p, summaries)

	snap := p.buildSmartRouteIndex(context.Background(), "zh")
	if len(snap.Conversations) != 42 {
		t.Fatalf("expected wide pool to retain all 42 conversations (>20 legacy cap), got %d", len(snap.Conversations))
	}

	var capturedPrompt string
	p.lsModelResponseHook = func(ctx context.Context, prompt, modelEnum string) (string, error) {
		capturedPrompt = prompt
		return `{"candidates":[{"action":"continue_conversation","targetCascadeId":"casc-pool-38","confidence":0.93,"reason":"匹配证书轮换排障会话"}]}`, nil
	}

	req := httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(`{"prompt":"继续看刚才那个 Kubernetes Ingress TLS 证书轮换为什么没有自动续签","lang":"zh"}`))
	rec := httptest.NewRecorder()
	p.HandleSmartRoute(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(capturedPrompt, "casc-pool-38") {
		t.Fatalf("expected rank-#38 target conversation casc-pool-38 to be rescued into LLM hybrid shortlist")
	}
	// Verify prompt shortlist remains bounded (doesn't dump all 42 conversations unfiltered)
	if strings.Count(capturedPrompt, `"cid":"casc-pool-`) > smartRouteShortlistMaxConvs {
		t.Fatalf("expected shortlist capped at <=%d conversations, got %d",
			smartRouteShortlistMaxConvs, strings.Count(capturedPrompt, `"cid":"casc-pool-`))
	}
	var resp SmartRouteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Candidates) == 0 || resp.Candidates[0].TargetCascadeID != "casc-pool-38" {
		t.Fatalf("expected casc-pool-38 as top candidate, got %+v", resp.Candidates)
	}
}

func TestSmartRoute_CalibrationGuardsPreventFalseAutoCommit(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	p, iosDir, _, _ := setupSmartRouteTestProxy(t, now)

	injectSmartRouteTestSummaries(t, p, map[string]map[string]interface{}{
		"casc-old-ios": {
			"summary":          "优化 iOS 列表滚动性能",
			"annotations":      map[string]interface{}{"title": "优化 iOS 列表滚动性能"},
			"status":           "CASCADE_RUN_STATUS_IDLE",
			"stepCount":        8,
			"lastModifiedTime": now.Add(-3 * time.Hour).Format(time.RFC3339),
			"trajectoryMetadata": map[string]interface{}{
				"projectId":     "proj-ios",
				"workspaceUris": []string{filePathToURI(iosDir)},
			},
		},
	})

	// A. Multi-workspace explicit mention -> must force disambiguate_10s even when LLM claims 0.94
	p.lsModelResponseHook = func(ctx context.Context, prompt, modelEnum string) (string, error) {
		return `{"candidates":[{"action":"create_in_workspace","projectId":"proj-ios","confidence":0.94,"reason":"涉及客户端"}]}`, nil
	}
	recA := httptest.NewRecorder()
	p.HandleSmartRoute(recA, httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(`{"prompt":"把 ios-client 和 go-gateway 的 WebSocket 协议版本统一升级一下","lang":"zh"}`)))
	var respA SmartRouteResponse
	_ = json.Unmarshal(recA.Body.Bytes(), &respA)
	if respA.Mode != SmartRouteModeDisambiguate10S {
		t.Fatalf("expected multi-workspace prompt to stay in disambiguate_10s, got mode=%q", respA.Mode)
	}

	// B. New structured task spec header -> must NOT auto-commit continue_conversation even at 0.94
	p.lsModelResponseHook = func(ctx context.Context, prompt, modelEnum string) (string, error) {
		return `{"candidates":[{"action":"continue_conversation","targetCascadeId":"casc-old-ios","confidence":0.94,"reason":"同属 iOS 项目"}]}`, nil
	}
	recB := httptest.NewRecorder()
	p.HandleSmartRoute(recB, httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(`{"prompt":"# 任务目标：重构 iOS 客户端导航栏架构\n## 一、背景\n需要重新设计底部栏","lang":"zh"}`)))
	var respB SmartRouteResponse
	_ = json.Unmarshal(recB.Body.Bytes(), &respB)
	if respB.Mode != SmartRouteModeDisambiguate10S {
		t.Fatalf("expected structured new-task spec to block continue auto-commit, got mode=%q", respB.Mode)
	}

	// C. Short underspecified prompt (<14 runes, no attachment, no workspace name) -> must NOT auto-commit at 0.89
	p.lsModelResponseHook = func(ctx context.Context, prompt, modelEnum string) (string, error) {
		return `{"candidates":[{"action":"create_in_workspace","projectId":"proj-ios","confidence":0.89,"reason":"猜测移动端"}]}`, nil
	}
	recC := httptest.NewRecorder()
	p.HandleSmartRoute(recC, httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(`{"prompt":"这个按钮为什么没反应？","lang":"zh"}`)))
	var respC SmartRouteResponse
	_ = json.Unmarshal(recC.Body.Bytes(), &respC)
	if respC.Mode != SmartRouteModeDisambiguate10S {
		t.Fatalf("expected short underspecified prompt to stay in disambiguate_10s, got mode=%q", respC.Mode)
	}
}

func TestSmartRoute_PrefsEngineConfigSSRFAndWSBroadcast(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	p, _, _, _ := setupSmartRouteTestProxy(t, now)

	// 1. Legacy prefs JSON on disk without engine fields must upgrade cleanly to builtin + gemini-4-hydrogen-high
	legacyPath := smartRoutePrefsFilePath()
	if err := os.WriteFile(legacyPath, []byte(`{"showHistoryFolder":true,"autoCountdownSec":3,"disambiguateCountdownSec":8}`), 0o600); err != nil {
		t.Fatal(err)
	}
	smartRouteStoreMu.Lock()
	cachedSmartPrefs = nil
	smartRouteStoreMu.Unlock()

	getRec := httptest.NewRecorder()
	p.HandleSmartRoutePrefs(getRec, httptest.NewRequest(http.MethodGet, "/gateway/smart-route/prefs", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET prefs status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	var got struct {
		ShowHistoryFolder        bool                          `json:"showHistoryFolder"`
		AutoCountdownSec         int                           `json:"autoCountdownSec"`
		DisambiguateCountdownSec int                           `json:"disambiguateCountdownSec"`
		EngineMode               string                        `json:"engineMode"`
		BuiltinModel             string                        `json:"builtinModel"`
		ResolvedModelID          string                        `json:"resolvedModelId"`
		ResolvedModelName        string                        `json:"resolvedModelName"`
		BuiltinModels            []SmartRouteBuiltinModelOption `json:"builtinModels"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.ShowHistoryFolder || got.AutoCountdownSec != 3 || got.DisambiguateCountdownSec != 8 {
		t.Fatalf("legacy numeric/bool fields lost on upgrade: %+v", got)
	}
	if got.EngineMode != SmartRouteEngineBuiltin || got.BuiltinModel != SmartRouteDefaultBuiltinModelID || got.ResolvedModelName != SmartRouteDefaultBuiltinModelName {
		t.Fatalf("expected upgraded default builtin Hydrogen High, got %+v", got)
	}
	if len(got.BuiltinModels) == 0 || got.BuiltinModels[0].ID != SmartRouteDefaultBuiltinModelID || !got.BuiltinModels[0].Recommended {
		t.Fatalf("expected Hydrogen High promoted first in builtinModels, got %+v", got.BuiltinModels)
	}

	// 2. SSRF protection on customBaseUrl rejects cloud metadata IP 169.254.169.254
	ssrfRec := httptest.NewRecorder()
	p.HandleSmartRoutePrefs(ssrfRec, httptest.NewRequest(http.MethodPost, "/gateway/smart-route/prefs",
		strings.NewReader(`{"engineMode":"openai","customBaseUrl":"http://169.254.169.254/latest/meta-data"}`)))
	if ssrfRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting metadata SSRF URL, got %d body=%s", ssrfRec.Code, ssrfRec.Body.String())
	}

	// 3. POST prefs broadcasts smart_route_prefs_changed frame over /gateway/events WebSocket
	gw := httptest.NewServer(http.HandlerFunc(p.HandleEvents))
	defer gw.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial /gateway/events: %v", err)
	}
	defer conn.Close()

	frames := make(chan eventsFrame, 8)
	go func() {
		defer close(frames)
		for {
			var f eventsFrame
			if err := conn.ReadJSON(&f); err != nil {
				return
			}
			frames <- f
		}
	}()

	waitFrame := func(want string) eventsFrame {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			select {
			case f, ok := <-frames:
				if !ok {
					t.Fatalf("ws closed before %q", want)
				}
				if f.Type == want {
					return f
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %q", want)
			}
		}
	}

	waitFrame("hello")
	updRec := httptest.NewRecorder()
	p.HandleSmartRoutePrefs(updRec, httptest.NewRequest(http.MethodPost, "/gateway/smart-route/prefs",
		strings.NewReader(`{"engineMode":"builtin","builtinModel":"gemini-4-hydrogen-medium","autoCountdownSec":5}`)))
	if updRec.Code != http.StatusOK {
		t.Fatalf("POST prefs status=%d body=%s", updRec.Code, updRec.Body.String())
	}
	ev := waitFrame("smart_route_prefs_changed")
	if ev.TS <= 0 {
		t.Fatalf("expected non-zero timestamp on smart_route_prefs_changed frame: %+v", ev)
	}
}

func TestPreferredThinkingLevelForBuiltinModel(t *testing.T) {
	// Reasoning models MUST use LOW (empirically verified: MINIMAL returns HTTP 400 on Hydrogen/Carbon/Neon/Claude)
	for _, m := range []AIAssistModelInfo{
		{ID: "gemini-4-hydrogen-high", Enum: "MODEL_PLACEHOLDER_M525", Name: "Gemini 4 Hydrogen (High)"},
		{ID: "gemini-4-hydrogen-medium", Enum: "MODEL_PLACEHOLDER_M526", Name: "Gemini 4 Hydrogen (Medium)"},
		{ID: "gemini-4-hydrogen-low", Enum: "MODEL_PLACEHOLDER_M527", Name: "Gemini 4 Hydrogen (Low)"},
		{ID: "gemini-4-carbon-high", Enum: "MODEL_PLACEHOLDER_M427", Name: "Gemini 4 Carbon (High)"},
		{ID: "gemini-4-neon-high", Enum: "MODEL_PLACEHOLDER_M532", Name: "Gemini 4 Neon (High)"},
		{ID: "claude-sonnet-5-5-high", Enum: "MODEL_PLACEHOLDER_M405", Name: "Claude Sonnet 5.5 (High)"},
	} {
		if got := preferredThinkingLevelForBuiltinModel(m); got != "GET_MODEL_RESPONSE_THINKING_LEVEL_LOW" {
			t.Fatalf("model %s (%s): expected LOW thinking level, got %q", m.ID, m.Enum, got)
		}
	}
	// Flash Lite models support MINIMAL cleanly
	for _, m := range []AIAssistModelInfo{
		{ID: "gemini-3.5-flash-lite", Enum: "MODEL_PLACEHOLDER_M198", Name: "Gemini 3.5 Flash Lite"},
		{ID: "gemini-3.1-flash-lite", Enum: "MODEL_PLACEHOLDER_M50", Name: "Gemini 3.1 Flash Lite"},
	} {
		if got := preferredThinkingLevelForBuiltinModel(m); got != "GET_MODEL_RESPONSE_THINKING_LEVEL_MINIMAL" {
			t.Fatalf("model %s (%s): expected MINIMAL thinking level, got %q", m.ID, m.Enum, got)
		}
	}
}

func TestSmartRoute_HistoryDebugTraceAndDetailEndpoint(t *testing.T) {
	now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
	p, iosDir, _, _ := setupSmartRouteTestProxy(t, now)

	injectSmartRouteTestSummaries(t, p, map[string]map[string]interface{}{
		"casc-trace-1": {
			"summary":          "优化 iOS 列表下拉刷新",
			"annotations":      map[string]interface{}{"title": "优化 iOS 列表下拉刷新"},
			"status":           "CASCADE_RUN_STATUS_IDLE",
			"stepCount":        5,
			"lastModifiedTime": now.Add(-12 * time.Minute).Format(time.RFC3339),
			"trajectoryMetadata": map[string]interface{}{
				"projectId":     "proj-ios",
				"workspaceUris": []string{filePathToURI(iosDir)},
			},
		},
	})

	p.lsModelResponseHook = func(ctx context.Context, prompt, modelEnum string) (string, error) {
		return `{"candidates":[
			{"action":"create_in_workspace","projectId":"proj-ghost-hallucinated","confidence":0.95,"reason":"编造工作区"},
			{"action":"create_in_workspace","projectId":"proj-ios","confidence":0.91,"reason":"匹配 iOS 客户端"}
		]}`, nil
	}

	fakeSecret := "sk-live-secret-should-never-appear-in-history-12345678"
	reqBody, _ := json.Marshal(SmartRouteRequest{
		Prompt: "排查 ios-client 下拉刷新卡顿，日志里带了 " + fakeSecret,
		Lang:   "zh",
	})
	rec := httptest.NewRecorder()
	p.HandleSmartRoute(rec, httptest.NewRequest(http.MethodPost, "/gateway/smart-route", bytes.NewReader(reqBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("smart-route status=%d body=%s", rec.Code, rec.Body.String())
	}
	var routeResp SmartRouteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &routeResp); err != nil {
		t.Fatal(err)
	}
	if routeResp.RouteID == "" {
		t.Fatalf("expected non-empty routeId")
	}

	// 1. List endpoint strips heavy sentPrompt by default, sets hasSentPrompt=true, and exposes debugTrace
	listRec := httptest.NewRecorder()
	p.HandleSmartRouteHistory(listRec, httptest.NewRequest(http.MethodGet, "/gateway/smart-route/history?limit=10", nil))
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET history list status=%d", listRec.Code)
	}
	var listResp struct {
		Items []SmartRouteHistoryEntry `json:"items"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Items) != 1 {
		t.Fatalf("expected 1 history item, got %d", len(listResp.Items))
	}
	it := listResp.Items[0]
	if !it.HasSentPrompt || it.SentPrompt != "" {
		t.Fatalf("expected list view to set hasSentPrompt=true and omit sentPrompt, got has=%v len=%d", it.HasSentPrompt, len(it.SentPrompt))
	}
	if it.DebugTrace == nil || len(it.DebugTrace.Steps) < 4 || len(it.DebugTrace.Shortlist) != 1 || len(it.DebugTrace.DroppedCandidates) != 1 || it.DebugTrace.CalibrationReason == "" {
		t.Fatalf("expected populated debugTrace with steps/shortlist/droppedCandidates/calibrationReason, got %+v", it.DebugTrace)
	}

	// 2. Outcome patch must preserve sentPrompt and debugTrace intact
	patchBody := fmt.Sprintf(`{"routeId":%q,"status":"committed","outcome":"manual","chosenAction":"create_in_workspace","chosenProjectId":"proj-ios","chosenWorkspaceName":"iOS 客户端","chosenCascadeId":"casc-final-99"}`, routeResp.RouteID)
	patchRec := httptest.NewRecorder()
	p.HandleSmartRouteHistory(patchRec, httptest.NewRequest(http.MethodPost, "/gateway/smart-route/history", strings.NewReader(patchBody)))
	if patchRec.Code != http.StatusOK {
		t.Fatalf("POST history outcome status=%d", patchRec.Code)
	}

	// 3. Detail endpoint (?id=...) returns full redacted sentPrompt + debugTrace + rawReply + chosen outcome
	detRec := httptest.NewRecorder()
	p.HandleSmartRouteHistory(detRec, httptest.NewRequest(http.MethodGet, "/gateway/smart-route/history?id="+routeResp.RouteID, nil))
	if detRec.Code != http.StatusOK {
		t.Fatalf("GET history detail status=%d body=%s", detRec.Code, detRec.Body.String())
	}
	var detResp struct {
		Item SmartRouteHistoryEntry `json:"item"`
	}
	if err := json.Unmarshal(detRec.Body.Bytes(), &detResp); err != nil {
		t.Fatal(err)
	}
	full := detResp.Item
	if full.SentPrompt == "" || !strings.Contains(full.SentPrompt, "Workspaces JSON:") || !strings.Contains(full.SentPrompt, "casc-trace-1") {
		t.Fatalf("expected full sentPrompt with Workspaces JSON and shortlisted conv, got len=%d", len(full.SentPrompt))
	}
	if strings.Contains(full.SentPrompt, fakeSecret) || strings.Contains(full.Prompt, fakeSecret) {
		t.Fatalf("unredacted secret leaked into persisted smart route history!")
	}
	if full.ChosenCascadeID != "casc-final-99" || full.DebugTrace == nil || len(full.DebugTrace.DroppedCandidates) != 1 {
		t.Fatalf("outcome patch clobbered debugTrace or failed to save chosenCascadeId: %+v", full)
	}
}

// blockingRichProfileHook makes slowDir block (like a TCC-protected or stale-mount directory)
// until release is closed; other directories use the real safe reader.
func blockingRichProfileHook(p *Proxy, slowDir string, slowCalls *int32, release <-chan struct{}) func(string) (string, string, string, []string) {
	return func(dir string) (string, string, string, []string) {
		if dir == filepath.Clean(slowDir) {
			atomic.AddInt32(slowCalls, 1)
			<-release
			return "slow doc", "", "", nil
		}
		return p.readSafeWorkspaceRichProfile(dir)
	}
}

func TestSmartRoute_SlowWorkspaceRichProfileTimeoutAndInflightDedup(t *testing.T) {
	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	p, _, goDir, _ := setupSmartRouteTestProxy(t, now)
	slowDir := filepath.Join(t.TempDir(), "Downloads")
	if err := os.MkdirAll(slowDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baseProjects := p.smartRoute.projectsHook
	p.smartRoute.projectsHook = func() ([]ProjectItem, error) {
		items, err := baseProjects()
		return append(items, ProjectItem{ID: "proj-slow", Name: "Downloads", URI: filePathToURI(slowDir), Path: slowDir, IsWorkspace: true}), err
	}

	var slowCalls int32
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	p.smartRoute.richTimeout = 80 * time.Millisecond
	p.smartRoute.richProfileHook = blockingRichProfileHook(p, slowDir, &slowCalls, release)

	for round := 0; round < 3; round++ {
		p.invalidateSmartRouteCache()
		start := time.Now()
		snap := p.buildSmartRouteIndex(context.Background(), "zh")
		if el := time.Since(start); el > 1500*time.Millisecond {
			t.Fatalf("round %d: buildSmartRouteIndex blocked on slow workspace for %v", round, el)
		}
		var slowWS, iosWS *smartRouteWorkspaceProfile
		for i := range snap.Workspaces {
			switch snap.Workspaces[i].ProjectID {
			case "proj-slow":
				slowWS = &snap.Workspaces[i]
			case "proj-ios":
				iosWS = &snap.Workspaces[i]
			}
		}
		if slowWS == nil || slowWS.DocSummary != "" || slowWS.DirBase != "Downloads" || slowWS.PathHint == "" {
			t.Fatalf("round %d: slow workspace should keep basic hints only, got %+v", round, slowWS)
		}
		if iosWS == nil || !strings.Contains(iosWS.DocSummary, "SwiftUI") {
			t.Fatalf("round %d: healthy workspace lost rich profile: %+v", round, iosWS)
		}
		if strings.Contains(iosWS.DocSummary, "SUPER_SECRET_ENV_VALUE") || strings.Contains(iosWS.DocSummary, "OUTSIDE_SYMLINK_SECRET") {
			t.Fatalf("round %d: secret leaked into rich profile: %q", round, iosWS.DocSummary)
		}
	}
	if n := atomic.LoadInt32(&slowCalls); n != 1 {
		t.Fatalf("expected one in-flight probe for the hung path across requests, got %d", n)
	}

	// Full request still routes to a healthy workspace well within the client timeout.
	p.invalidateSmartRouteCache()
	p.lsModelResponseHook = func(ctx context.Context, prompt, modelEnum string) (string, error) {
		return fmt.Sprintf(`{"candidates":[{"action":"create_in_workspace","projectId":"proj-go","workspaceUri":%q,"confidence":0.93,"reason":"网关"}]}`, filePathToURI(goDir)), nil
	}
	start := time.Now()
	rec := httptest.NewRecorder()
	p.HandleSmartRoute(rec, httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(`{"prompt":"修复网关 WebSocket 重连","lang":"zh"}`)))
	if el := time.Since(start); el > 1500*time.Millisecond {
		t.Fatalf("HandleSmartRoute blocked on slow workspace for %v", el)
	}
	var resp SmartRouteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s", rec.Code, err, rec.Body.String())
	}
	if len(resp.Candidates) == 0 || resp.Candidates[0].ProjectID != "proj-go" {
		t.Fatalf("expected proj-go routed despite slow workspace, got %+v", resp.Candidates)
	}
	if n := atomic.LoadInt32(&slowCalls); n != 1 {
		t.Fatalf("expected in-flight dedup to hold for HandleSmartRoute too, got %d probes", n)
	}

	// Once the hung directory unblocks, the in-flight entry is cleared so later requests can re-probe.
	p.smartRoute.mu.Lock()
	probe := p.smartRoute.richInflight[filepath.Clean(slowDir)]
	p.smartRoute.mu.Unlock()
	if probe == nil {
		t.Fatal("expected slow probe to still be in flight")
	}
	release <- struct{}{} // unblock the single hung probe
	<-probe.done
	p.smartRoute.mu.RLock()
	_, still := p.smartRoute.richInflight[filepath.Clean(slowDir)]
	p.smartRoute.mu.RUnlock()
	if still {
		t.Fatal("in-flight entry not cleared after probe completed")
	}
}

func TestSmartRoute_ClientCancelAbortsWithoutHistory(t *testing.T) {
	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	body := `{"prompt":"修复 iOS 客户端下拉刷新动画卡顿","lang":"zh"}`

	t.Run("cancel during index build", func(t *testing.T) {
		p, iosDir, _, _ := setupSmartRouteTestProxy(t, now)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		release := make(chan struct{})
		defer close(release)
		p.smartRoute.richTimeout = 10 * time.Second // only ctx cancellation can unblock the build
		p.smartRoute.richProfileHook = func(dir string) (string, string, string, []string) {
			if dir == filepath.Clean(iosDir) {
				cancel() // client disconnects while a workspace is hung
				<-release
			}
			return "", "", "", nil
		}
		var llmCalls int32
		p.lsModelResponseHook = func(ctx context.Context, prompt, modelEnum string) (string, error) {
			atomic.AddInt32(&llmCalls, 1)
			return `{"candidates":[]}`, nil
		}

		start := time.Now()
		rec := httptest.NewRecorder()
		p.HandleSmartRoute(rec, httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(body)).WithContext(ctx))
		if el := time.Since(start); el > 2*time.Second {
			t.Fatalf("HandleSmartRoute did not abort promptly on cancel: %v", el)
		}
		if n := atomic.LoadInt32(&llmCalls); n != 0 {
			t.Fatalf("LLM must not be called after client cancel, got %d calls", n)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("expected no response body after cancel, got %s", rec.Body.String())
		}
		if _, err := os.Stat(smartRouteHistoryFilePath()); !os.IsNotExist(err) {
			t.Fatalf("smart_route_history.json must not be written on cancel, stat err=%v", err)
		}
		if h := listSmartRouteHistory(0); len(h) != 0 {
			t.Fatalf("expected empty history, got %d entries", len(h))
		}
	})

	t.Run("cancel during inference", func(t *testing.T) {
		p, _, _, _ := setupSmartRouteTestProxy(t, now)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		p.lsModelResponseHook = func(ctx context.Context, prompt, modelEnum string) (string, error) {
			cancel()
			return "", ctx.Err()
		}
		rec := httptest.NewRecorder()
		p.HandleSmartRoute(rec, httptest.NewRequest(http.MethodPost, "/gateway/smart-route", strings.NewReader(body)).WithContext(ctx))
		if rec.Body.Len() != 0 {
			t.Fatalf("expected no fallback response after cancel, got %s", rec.Body.String())
		}
		if _, err := os.Stat(smartRouteHistoryFilePath()); !os.IsNotExist(err) {
			t.Fatalf("smart_route_history.json must not be written on cancel, stat err=%v", err)
		}
	})
}

func TestSmartRoute_RichProfileProbePanicRecovers(t *testing.T) {
	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	p, iosDir, _, _ := setupSmartRouteTestProxy(t, now)
	key := filepath.Clean(iosDir)

	var calls int32
	p.smartRoute.richProfileHook = func(dir string) (string, string, string, []string) {
		if dir == key && atomic.AddInt32(&calls, 1) == 1 {
			panic("simulated rich profile read panic")
		}
		return p.readSafeWorkspaceRichProfile(dir)
	}

	probe := p.startRichProfileProbe(iosDir)
	select {
	case <-probe.done:
	case <-time.After(2 * time.Second):
		t.Fatal("probe.done not closed after panic; waiters would block forever")
	}
	p.smartRoute.mu.RLock()
	_, stuck := p.smartRoute.richInflight[key]
	p.smartRoute.mu.RUnlock()
	if stuck {
		t.Fatal("richInflight entry not cleaned after panic")
	}
	if probe.res.docSummary != "" {
		t.Fatalf("panicked probe should yield empty profile, got %+v", probe.res)
	}

	// Next request re-probes the same path and gets the real profile.
	p.invalidateSmartRouteCache()
	snap := p.buildSmartRouteIndex(context.Background(), "zh")
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Fatalf("expected path to be re-probed after panic, got %d calls", n)
	}
	for _, ws := range snap.Workspaces {
		if ws.ProjectID == "proj-ios" && !strings.Contains(ws.DocSummary, "SwiftUI") {
			t.Fatalf("re-probe after panic lost rich profile: %+v", ws)
		}
	}
}
