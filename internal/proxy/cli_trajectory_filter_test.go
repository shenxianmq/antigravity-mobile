package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"antigravity-mobile/internal/inspector"
)

func TestHideCLIOnlyTrajectoriesAndProjectOnDesktopUpstream(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"trajectorySummaries": map[string]interface{}{
					"desktop-1": map[string]interface{}{
						"summary":          "Normal Desktop Session",
						"status":           "CASCADE_RUN_STATUS_IDLE",
						"stepCount":        5,
						"lastModifiedTime": "2026-12-25T16:00:00Z",
						"trajectoryMetadata": map[string]interface{}{
							"projectId":       "proj-real",
							"interactionMode": "INTERACTION_MODE_INTERACTIVE",
						},
					},
					"cli-default-1": map[string]interface{}{
						"summary":          "One-shot CLI task",
						"source":           "CORTEX_TRAJECTORY_SOURCE_CLI",
						"status":           "CASCADE_RUN_STATUS_IDLE",
						"stepCount":        4,
						"lastModifiedTime": "2026-12-25T16:05:00Z",
						"workspaceName":    "CLI Project",
						"trajectoryMetadata": map[string]interface{}{
							"projectId":       "default-cli-project",
							"interactionMode": "INTERACTION_MODE_NON_INTERACTIVE",
						},
					},
					"cli-in-real-proj": map[string]interface{}{
						"summary":          "CLI task under real project",
						"source":           "CORTEX_TRAJECTORY_SOURCE_CLI",
						"status":           "CASCADE_RUN_STATUS_IDLE",
						"stepCount":        3,
						"lastModifiedTime": "2026-12-25T16:06:00Z",
						"trajectoryMetadata": map[string]interface{}{
							"projectId":       "proj-real",
							"interactionMode": "INTERACTION_MODE_NON_INTERACTIVE",
						},
					},
					"cli-archived-1": map[string]interface{}{
						"summary":          "Archived CLI task",
						"source":           "CORTEX_TRAJECTORY_SOURCE_CLI",
						"status":           "CASCADE_RUN_STATUS_IDLE",
						"stepCount":        2,
						"lastModifiedTime": "2026-12-25T15:00:00Z",
						"annotations": map[string]interface{}{
							"archived": true,
						},
						"trajectoryMetadata": map[string]interface{}{
							"projectId": "default-cli-project",
						},
					},
				},
			})
		case strings.HasSuffix(r.URL.Path, "/ListProjects"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"projects": []map[string]interface{}{
					{"projectId": "default-cli-project", "name": "CLI Project"},
					{"projectId": "proj-real", "name": "Real Project"},
				},
			})
		case strings.HasSuffix(r.URL.Path, "/ReadProjects"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"projects": map[string]interface{}{
					"default-cli-project": map[string]interface{}{"name": "CLI Project"},
					"proj-real":           map[string]interface{}{"name": "Real Project"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse mock server url: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("parse mock server port: %v", err)
	}
	stub := &stubDiscoverer{
		info: &inspector.InstanceInfo{
			PID:       99998,
			Port:      port,
			CSRFToken: "test-csrf-token",
			IsHealthy: true,
		},
	}
	p := NewProxy(stub)
	t.Cleanup(p.Shutdown)

	// 1. Desktop upstream (!IsCLIUpstream) must filter out CLI-only trajectories.
	req := httptest.NewRequest(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	p.handleGetAllCascadeTrajectories(rec, req, port, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GetAllCascadeTrajectories status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		TrajectorySummaries map[string]json.RawMessage `json:"trajectorySummaries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if _, ok := listResp.TrajectorySummaries["desktop-1"]; !ok {
		t.Fatalf("expected desktop-1 to remain visible")
	}
	for _, hiddenID := range []string{"cli-default-1", "cli-in-real-proj", "cli-archived-1"} {
		if _, exists := listResp.TrajectorySummaries[hiddenID]; exists {
			t.Fatalf("expected %s to be hidden on Desktop upstream", hiddenID)
		}
	}
	if got := rec.Header().Get("X-Archived-Count"); got != "0" {
		t.Fatalf("expected X-Archived-Count=0 when only CLI item is archived, got %q", got)
	}

	// 2. Archived conversations endpoint must also exclude CLI-only items on Desktop upstream.
	archReq := httptest.NewRequest(http.MethodGet, "/gateway/conversations/archived?limit=50", nil)
	archRec := httptest.NewRecorder()
	p.ServeHTTP(archRec, archReq)
	if archRec.Code != http.StatusOK {
		t.Fatalf("HandleArchivedConversations status=%d body=%s", archRec.Code, archRec.Body.String())
	}
	if strings.Contains(archRec.Body.String(), "cli-archived-1") {
		t.Fatalf("expected cli-archived-1 to be excluded from archived list: %s", archRec.Body.String())
	}

	// 3. Projects list must exclude default-cli-project on Desktop upstream.
	projects, err := p.buildProjectsList(port, "")
	if err != nil {
		t.Fatalf("buildProjectsList: %v", err)
	}
	for _, prj := range projects {
		if strings.EqualFold(prj.ID, "default-cli-project") {
			t.Fatalf("expected default-cli-project to be excluded from projects list: %+v", prj)
		}
	}
}

func TestIsCLIOnlyTrajectoryHelpers(t *testing.T) {
	if !isCLIOnlyTrajectoryMap(map[string]interface{}{"source": "CORTEX_TRAJECTORY_SOURCE_CLI"}) {
		t.Fatal("expected CORTEX_TRAJECTORY_SOURCE_CLI to match")
	}
	if !isCLIOnlyTrajectoryMap(map[string]interface{}{
		"trajectoryMetadata": map[string]interface{}{"projectId": "default-cli-project"},
	}) {
		t.Fatal("expected default-cli-project to match")
	}
	if isCLIOnlyTrajectoryMap(map[string]interface{}{
		"trajectoryMetadata": map[string]interface{}{"projectId": "proj-123"},
	}) {
		t.Fatal("expected normal project not to match")
	}
}
