package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func resetPromptsCacheForTest() {
	globalAgyPlusPromptsCache.mu.Lock()
	globalAgyPlusPromptsCache.valid = false
	globalAgyPlusPromptsCache.path = ""
	globalAgyPlusPromptsCache.mu.Unlock()
}

func TestHandlePromptsReadsAndNormalizesJSON(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "prompts.json")
	payload := `{
		"version": 1,
		"categories": ["夫人锦囊", "审查把关"],
		"items": [
			{
				"id": "p-1",
				"name": "护魂再动刀",
				"category": "审查把关",
				"content": "  先拿真实历史证据回答 3 个问题  ",
				"action": "fill",
				"note": "瘦身前点",
				"lastUsedAt": 1798468933916
			},
			{
				"id": "p-2",
				"name": "直发测试",
				"category": "额外分类",
				"content": "立即执行",
				"action": "send"
			},
			{
				"id": "bad-empty",
				"name": "无正文",
				"category": "夫人锦囊",
				"content": "   "
			}
		]
	}`
	if err := os.WriteFile(fp, []byte(payload), 0o600); err != nil {
		t.Fatalf("write prompts.json: %v", err)
	}
	old := agyPlusPromptsPathOverride
	agyPlusPromptsPathOverride = fp
	resetPromptsCacheForTest()
	defer func() {
		agyPlusPromptsPathOverride = old
		resetPromptsCacheForTest()
	}()

	p := &Proxy{}
	rec := httptest.NewRecorder()
	p.HandlePrompts(rec, httptest.NewRequest(http.MethodGet, "/gateway/prompts", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /gateway/prompts status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var resp AgyPlusPromptsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.Available {
		t.Fatalf("expected available=true")
	}
	if len(resp.Categories) != 3 || resp.Categories[0] != "夫人锦囊" || resp.Categories[2] != "额外分类" {
		t.Fatalf("unexpected categories: %#v", resp.Categories)
	}
	if len(resp.Items) != 2 {
		t.Fatalf("expected 2 valid items, got %d", len(resp.Items))
	}
	if resp.Items[0].Content != "先拿真实历史证据回答 3 个问题" || resp.Items[0].Action != "fill" {
		t.Fatalf("unexpected item[0]: %#v", resp.Items[0])
	}
	if resp.Items[1].Action != "send" {
		t.Fatalf("unexpected item[1]: %#v", resp.Items[1])
	}
}

func TestHandlePromptsMissingAndCorruptAndMethodNotAllowed(t *testing.T) {
	dir := t.TempDir()
	old := agyPlusPromptsPathOverride
	defer func() {
		agyPlusPromptsPathOverride = old
		resetPromptsCacheForTest()
	}()

	p := &Proxy{}

	// 1. Missing file -> 200 with available=false
	agyPlusPromptsPathOverride = filepath.Join(dir, "missing.json")
	resetPromptsCacheForTest()
	rec := httptest.NewRecorder()
	p.HandlePrompts(rec, httptest.NewRequest(http.MethodGet, "/gateway/prompts", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("missing status = %d", rec.Code)
	}
	var resp AgyPlusPromptsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode missing: %v", err)
	}
	if resp.Available || len(resp.Items) != 0 {
		t.Fatalf("expected unavailable empty response, got %#v", resp)
	}

	// 2. Corrupt JSON -> 200 with available=false and error message
	corruptPath := filepath.Join(dir, "corrupt.json")
	_ = os.WriteFile(corruptPath, []byte("{bad json"), 0o600)
	agyPlusPromptsPathOverride = corruptPath
	resetPromptsCacheForTest()
	rec2 := httptest.NewRecorder()
	p.HandlePrompts(rec2, httptest.NewRequest(http.MethodGet, "/gateway/prompts", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("corrupt status = %d", rec2.Code)
	}
	var resp2 AgyPlusPromptsResponse
	_ = json.Unmarshal(rec2.Body.Bytes(), &resp2)
	if resp2.Available || resp2.Error == "" {
		t.Fatalf("expected corrupt error response, got %#v", resp2)
	}

	// 3. POST -> 405
	rec3 := httptest.NewRecorder()
	p.HandlePrompts(rec3, httptest.NewRequest(http.MethodPost, "/gateway/prompts", nil))
	if rec3.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", rec3.Code)
	}
}
