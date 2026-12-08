package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"antigravity-mobile/internal/inspector"
)

func TestWorkspaceAliasProjectIDIsolationAndRemoteURI(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("MULTIGRAVITY_DATA_DIR", tmp)
	// Reset cached alias state between tests.
	workspaceAliasesMu.Lock()
	cachedAliasesMap = nil
	workspaceAliasesMu.Unlock()

	// 1. Remote SSH URI must NOT be mangled by filepath.Clean.
	remoteURI := "vscode-remote://ssh-remote+unraid/mnt/user/work/trans/"
	gotKey := normalizeWorkspaceKey(remoteURI)
	if gotKey != "vscode-remote://ssh-remote+unraid/mnt/user/work/trans" {
		t.Fatalf("normalizeWorkspaceKey mangled remote URI: got %q", gotKey)
	}

	// 2. Two projects sharing the same folder path must retain independent aliases via projectId.
	p := NewProxy(inspector.NewInspector(5 * time.Second))
	p.lastReadProjectsResp = []byte(`{"projects":[]}`)

	postAlias := func(body map[string]string) {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/gateway/projects/alias", bytes.NewReader(b))
		rec := httptest.NewRecorder()
		p.HandleProjectAlias(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /gateway/projects/alias status=%d body=%s", rec.Code, rec.Body.String())
		}
	}

	postAlias(map[string]string{"projectId": "proj-alpha", "path": "/Users/dev/shared", "alias": "Alpha View"})
	postAlias(map[string]string{"projectId": "proj-beta", "path": "/Users/dev/shared", "alias": "Beta View"})

	if p.lastReadProjectsResp != nil {
		t.Fatalf("expected invalidateProjectsCache to clear lastReadProjectsResp")
	}
	if p.events.currentProjectsRev() < 2 {
		t.Fatalf("expected projectsRev >= 2 after two alias writes, got %d", p.events.currentProjectsRev())
	}

	aliases := loadWorkspaceAliases()
	if got := resolveWorkspaceAlias(aliases, "proj-alpha", "/Users/dev/shared", ""); got != "Alpha View" {
		t.Fatalf("proj-alpha alias = %q, want Alpha View", got)
	}
	if got := resolveWorkspaceAlias(aliases, "proj-beta", "/Users/dev/shared", ""); got != "Beta View" {
		t.Fatalf("proj-beta alias = %q, want Beta View", got)
	}

	// Clear proj-alpha alias without affecting proj-beta.
	postAlias(map[string]string{"projectId": "proj-alpha", "path": "/Users/dev/shared", "alias": ""})
	aliases = loadWorkspaceAliases()
	if got := resolveWorkspaceAlias(aliases, "proj-alpha", "/Users/dev/shared", ""); got != "" {
		t.Fatalf("expected proj-alpha alias cleared, got %q", got)
	}
	if got := resolveWorkspaceAlias(aliases, "proj-beta", "/Users/dev/shared", ""); got != "Beta View" {
		t.Fatalf("proj-beta alias disturbed after clearing alpha: %q", got)
	}
}

func TestWorkspaceVisibilityHideUnhideAndHostDiskSafetyInvariant(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("MULTIGRAVITY_DATA_DIR", tmp)
	hiddenWorkspacesMu.Lock()
	cachedHiddenEntries = nil
	hiddenWorkspacesMu.Unlock()

	// Create a real host workspace directory with user source code that MUST NEVER be touched.
	hostWorkspace := filepath.Join(tmp, "user_repo_trans")
	if err := os.MkdirAll(hostWorkspace, 0755); err != nil {
		t.Fatalf("mkdir hostWorkspace: %v", err)
	}
	sentinelFile := filepath.Join(hostWorkspace, "main.go")
	if err := os.WriteFile(sentinelFile, []byte("package main\n"), 0644); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}

	p := NewProxy(inspector.NewInspector(5 * time.Second))

	// 1. Virtual "chat" bucket must be rejected.
	reqChat := httptest.NewRequest(http.MethodPost, "/gateway/projects/visibility", bytes.NewReader([]byte(`{"action":"hide","key":"chat"}`)))
	recChat := httptest.NewRecorder()
	p.HandleProjectVisibility(recChat, reqChat)
	if recChat.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting virtual chat bucket, got %d", recChat.Code)
	}

	// 2. deleteConversations without confirmDeleteConversations=true must be rejected.
	reqNoConfirm := httptest.NewRequest(http.MethodPost, "/gateway/projects/visibility", bytes.NewReader([]byte(`{"action":"hide","projectId":"proj-1","path":"`+hostWorkspace+`","deleteConversations":true}`)))
	recNoConfirm := httptest.NewRecorder()
	p.HandleProjectVisibility(recNoConfirm, reqNoConfirm)
	if recNoConfirm.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting unconfirmed session deletion, got %d", recNoConfirm.Code)
	}

	// 3. Hide workspace (idempotent round-trip) + confirm host disk files remain 100% intact.
	hidePayload, _ := json.Marshal(map[string]interface{}{
		"action":    "hide",
		"projectId": "proj-1",
		"path":      hostWorkspace,
		"uri":       "file://" + hostWorkspace,
		"name":      "trans",
	})
	for round := 0; round < 2; round++ {
		req := httptest.NewRequest(http.MethodPost, "/gateway/projects/visibility", bytes.NewReader(hidePayload))
		rec := httptest.NewRecorder()
		p.HandleProjectVisibility(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("round %d hide failed: status=%d body=%s", round, rec.Code, rec.Body.String())
		}
	}

	// Verify GET returns exactly 1 hidden workspace.
	reqGet := httptest.NewRequest(http.MethodGet, "/gateway/projects/visibility", nil)
	recGet := httptest.NewRecorder()
	p.HandleProjectVisibility(recGet, reqGet)
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET visibility status=%d", recGet.Code)
	}
	var getResp struct {
		Hidden []HiddenWorkspaceEntry `json:"hidden"`
	}
	if err := json.Unmarshal(recGet.Body.Bytes(), &getResp); err != nil {
		t.Fatalf("decode GET visibility: %v", err)
	}
	if len(getResp.Hidden) != 1 || getResp.Hidden[0].ProjectID != "proj-1" {
		t.Fatalf("unexpected hidden entries: %+v", getResp.Hidden)
	}
	if !isWorkspaceHidden(loadHiddenWorkspaces(), "proj-1", "file://"+hostWorkspace, hostWorkspace, "trans") {
		t.Fatalf("expected isWorkspaceHidden == true")
	}

	// 4. Even confirmed delete_sessions MUST NEVER touch hostWorkspace on disk.
	delPayload, _ := json.Marshal(map[string]interface{}{
		"action":                     "delete_sessions",
		"projectId":                  "proj-1",
		"path":                       hostWorkspace,
		"confirmDeleteConversations": true,
	})
	reqDel := httptest.NewRequest(http.MethodPost, "/gateway/projects/visibility", bytes.NewReader(delPayload))
	recDel := httptest.NewRecorder()
	p.HandleProjectVisibility(recDel, reqDel)
	if recDel.Code != http.StatusOK {
		t.Fatalf("delete_sessions status=%d body=%s", recDel.Code, recDel.Body.String())
	}
	if data, err := os.ReadFile(sentinelFile); err != nil || string(data) != "package main\n" {
		t.Fatalf("CRITICAL DISK SAFETY VIOLATION: host workspace file altered/missing: err=%v data=%q", err, string(data))
	}

	// 5. Unhide restores cleanly.
	unhidePayload, _ := json.Marshal(map[string]interface{}{
		"action":    "unhide",
		"projectId": "proj-1",
		"path":      hostWorkspace,
	})
	reqUnhide := httptest.NewRequest(http.MethodPost, "/gateway/projects/visibility", bytes.NewReader(unhidePayload))
	recUnhide := httptest.NewRecorder()
	p.HandleProjectVisibility(recUnhide, reqUnhide)
	if recUnhide.Code != http.StatusOK {
		t.Fatalf("unhide status=%d body=%s", recUnhide.Code, recUnhide.Body.String())
	}
	if isWorkspaceHidden(loadHiddenWorkspaces(), "proj-1", "file://"+hostWorkspace, hostWorkspace, "trans") {
		t.Fatalf("expected workspace restored after unhide")
	}
}
