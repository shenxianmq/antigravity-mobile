package proxy

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"antigravity-mobile/internal/inspector"
)

func writeTestSubagentState(t *testing.T, home, owner, child, typeName, state string) {
	t.Helper()
	dir := filepath.Join(home, ".gemini", "antigravity", "brain", owner, ".system_generated", "subagents")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	payload := map[string]interface{}{
		"conversationId": child,
		"state":          state,
		"subagentDescriptor": map[string]interface{}{
			"typeName": typeName,
			"role":     "Test Role",
		},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal subagent: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, child+".json"), data, 0644); err != nil {
		t.Fatalf("write subagent: %v", err)
	}
}

func TestHasActiveTeamworkExecutionLifecycle(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MGY_ANTIGRAVITY_DATA_DIR", filepath.Join(home, ".gemini", "antigravity"))

	// 1. Interview phase only: teamwork_interviewer ALIVE -> must NOT report active execution
	writeTestSubagentState(t, home, "tw-root-interview", "tw-d1-interview", "teamwork", "SUBAGENT_STATE_ALIVE")
	writeTestSubagentState(t, home, "tw-d1-interview", "tw-interviewer-1", "teamwork_interviewer", "SUBAGENT_STATE_ALIVE")
	if HasActiveTeamworkExecution("tw-root-interview", nil, nil) {
		t.Fatalf("expected interview-only teamwork session to return false")
	}

	// 2. Execution phase: teamwork_orchestrator ALIVE -> true
	writeTestSubagentState(t, home, "tw-root-exec", "tw-d1-exec", "teamwork", "SUBAGENT_STATE_ALIVE")
	writeTestSubagentState(t, home, "tw-d1-exec", "tw-interviewer-2", "teamwork_interviewer", "SUBAGENT_STATE_KILLED")
	writeTestSubagentState(t, home, "tw-d1-exec", "tw-orch-1", "teamwork_orchestrator", "SUBAGENT_STATE_ALIVE")
	if !HasActiveTeamworkExecution("tw-root-exec", nil, nil) {
		t.Fatalf("expected active teamwork_orchestrator to return true")
	}

	// 3. Canceled root / coordinator / orchestrator -> false
	if HasActiveTeamworkExecution("tw-root-exec",
		map[string]string{"tw-root-exec": "CASCADE_RUN_STATUS_IDLE"},
		map[string]string{"tw-root-exec": "EXECUTOR_TERMINATION_REASON_USER_CANCELED"}) {
		t.Fatalf("expected canceled root to return false")
	}
	if HasActiveTeamworkExecution("tw-root-exec",
		map[string]string{"tw-orch-1": "CASCADE_RUN_STATUS_CANCELING"},
		nil) {
		t.Fatalf("expected canceling orchestrator to return false")
	}

	// 4. Victory audit phase: orchestrator KILLED, victory auditor ALIVE -> true
	writeTestSubagentState(t, home, "tw-d1-exec", "tw-orch-1", "teamwork_orchestrator", "SUBAGENT_STATE_KILLED")
	writeTestSubagentState(t, home, "tw-d1-exec", "tw-auditor-1", "teamwork_victory_auditor", "SUBAGENT_STATE_ALIVE")
	if !HasActiveTeamworkExecution("tw-root-exec", nil, nil) {
		t.Fatalf("expected active teamwork_victory_auditor to return true")
	}

	// 5. Completed: all depth-2 children KILLED (depth-1 teamwork remains ALIVE) -> false
	writeTestSubagentState(t, home, "tw-d1-exec", "tw-auditor-1", "teamwork_victory_auditor", "SUBAGENT_STATE_KILLED")
	if HasActiveTeamworkExecution("tw-root-exec", nil, nil) {
		t.Fatalf("expected completed teamwork session (all children KILLED) to return false")
	}
}

func TestFetchRawCascadeSummariesAndListPropagateActiveTeamwork(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MGY_ANTIGRAVITY_DATA_DIR", filepath.Join(home, ".gemini", "antigravity"))

	rootID := "tw-list-root"
	d1ID := "tw-list-d1"
	orchID := "tw-list-orch"
	writeTestSubagentState(t, home, rootID, d1ID, "teamwork", "SUBAGENT_STATE_ALIVE")
	writeTestSubagentState(t, home, d1ID, orchID, "teamwork_orchestrator", "SUBAGENT_STATE_ALIVE")

	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]interface{}{
			"trajectorySummaries": map[string]interface{}{
				rootID: map[string]interface{}{
					"summary":                         "Teamwork 全仓审查",
					"status":                          "CASCADE_RUN_STATUS_IDLE",
					"latestExecutorTerminationReason": "EXECUTOR_TERMINATION_REASON_NO_TOOL_CALL",
					"stepCount":                       28,
					"lastModifiedTime":                "2026-12-03T19:20:00Z",
				},
				d1ID: map[string]interface{}{
					"summary":          "Teamwork Coordinator",
					"status":           "CASCADE_RUN_STATUS_IDLE",
					"stepCount":        60,
					"lastModifiedTime": "2026-12-03T19:21:00Z",
					"trajectoryMetadata": map[string]interface{}{
						"parentConversationId": rootID,
						"rootConversationId":   rootID,
						"nestingDepth":         1,
					},
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer upstream.Close()

	port := upstream.Listener.Addr().(*net.TCPAddr).Port
	p := NewProxy(inspector.NewInspector(10 * time.Second))
	p.SetTestUpstream(port, "test-token")

	// 1. FetchRawCascadeSummariesWithMaxAge marks root in runningSubagents while orchestrator is ALIVE
	summaries, runningSubagents, err := p.FetchRawCascadeSummariesWithMaxAge(0)
	if err != nil {
		t.Fatalf("FetchRawCascadeSummariesWithMaxAge failed: %v", err)
	}
	if _, ok := summaries[rootID]; !ok {
		t.Fatalf("expected root summary present")
	}
	if !runningSubagents[rootID] {
		t.Fatalf("expected runningSubagents[%s]=true while teamwork_orchestrator is ALIVE", rootID)
	}

	// 2. GetAllCascadeTrajectories list API promotes active teamwork root to RUNNING
	req := httptest.NewRequest(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", nil)
	rec := httptest.NewRecorder()
	p.handleGetAllCascadeTrajectories(rec, req, port, "test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d", rec.Code)
	}
	var listResp struct {
		TrajectorySummaries map[string]map[string]interface{} `json:"trajectorySummaries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list resp: %v", err)
	}
	rootEntry := listResp.TrajectorySummaries[rootID]
	if rootEntry["status"] != "CASCADE_RUN_STATUS_RUNNING" || rootEntry["hasRunningSubagents"] != true {
		t.Fatalf("expected list entry promoted to RUNNING with hasRunningSubagents=true, got %+v", rootEntry)
	}

	// 3. Once orchestrator is KILLED, neither runningSubagents nor list promotes to RUNNING
	writeTestSubagentState(t, home, d1ID, orchID, "teamwork_orchestrator", "SUBAGENT_STATE_KILLED")
	_, runningAfter, err := p.FetchRawCascadeSummariesWithMaxAge(0)
	if err != nil {
		t.Fatalf("FetchRawCascadeSummariesWithMaxAge after kill failed: %v", err)
	}
	if runningAfter[rootID] {
		t.Fatalf("expected runningSubagents[%s]=false after teamwork_orchestrator KILLED", rootID)
	}
}

func TestTeamworkSubagentStateCacheReuseAndInvalidation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MGY_ANTIGRAVITY_DATA_DIR", filepath.Join(home, ".gemini", "antigravity"))
	brainBase := filepath.Join(home, ".gemini", "antigravity", "brain")

	// 1. Non-teamwork ordinary subagent directory reuses cached records while dir mtime is unchanged.
	nonTWRoot := "non-tw-cache-root"
	writeTestSubagentState(t, home, nonTWRoot, "research-child-1", "research", "SUBAGENT_STATE_ALIVE")
	recs1 := readSubagentStateRecords(brainBase, nonTWRoot)
	if len(recs1) != 1 || recs1[0].Descriptor.TypeName != "research" || recs1[0].State != "SUBAGENT_STATE_ALIVE" {
		t.Fatalf("unexpected initial non-teamwork records: %+v", recs1)
	}
	subDir := filepath.Join(brainBase, nonTWRoot, ".system_generated", "subagents")
	dirBefore, err := os.Stat(subDir)
	if err != nil {
		t.Fatalf("stat subDir: %v", err)
	}
	// Overwrite the file in-place (dir mtime remains unchanged); fast path must return cached record without re-reading.
	writeTestSubagentState(t, home, nonTWRoot, "research-child-1", "research", "SUBAGENT_STATE_KILLED")
	_ = os.Chtimes(subDir, dirBefore.ModTime(), dirBefore.ModTime())
	recs2 := readSubagentStateRecords(brainBase, nonTWRoot)
	if len(recs2) != 1 || recs2[0].State != "SUBAGENT_STATE_ALIVE" {
		t.Fatalf("expected non-teamwork directory to reuse cache while dir mtime unchanged, got %+v", recs2)
	}

	// 2. Teamwork in-place overwrite SUBAGENT_STATE_ALIVE -> SUBAGENT_STATE_KILLED is detected immediately.
	twRoot := "tw-cache-root"
	twCoord := "tw-cache-d1"
	twOrch := "tw-cache-orch"
	writeTestSubagentState(t, home, twRoot, twCoord, "teamwork", "SUBAGENT_STATE_ALIVE")
	writeTestSubagentState(t, home, twCoord, twOrch, "teamwork_orchestrator", "SUBAGENT_STATE_ALIVE")
	if !HasActiveTeamworkExecution(twRoot, nil, nil) {
		t.Fatalf("expected active teamwork execution while orchestrator is ALIVE")
	}

	coordSubDir := filepath.Join(brainBase, twCoord, ".system_generated", "subagents")
	coordDirBefore, err := os.Stat(coordSubDir)
	if err != nil {
		t.Fatalf("stat coordSubDir: %v", err)
	}
	writeTestSubagentState(t, home, twCoord, twOrch, "teamwork_orchestrator", "SUBAGENT_STATE_KILLED")
	// Preserve directory mtime to verify in-place file stat invalidation works even when dir mtime is unchanged.
	_ = os.Chtimes(coordSubDir, coordDirBefore.ModTime(), coordDirBefore.ModTime())
	if HasActiveTeamworkExecution(twRoot, nil, nil) {
		t.Fatalf("expected in-place ALIVE -> KILLED overwrite to be detected immediately")
	}

	// 3. Adding a new depth-2 teamwork_victory_auditor file is detected immediately.
	twAuditor := "tw-cache-auditor"
	writeTestSubagentState(t, home, twCoord, twAuditor, "teamwork_victory_auditor", "SUBAGENT_STATE_ALIVE")
	// Ensure directory mtime visibly advances even on coarse-granularity filesystems.
	bumped := coordDirBefore.ModTime().Add(2 * time.Second)
	_ = os.Chtimes(coordSubDir, bumped, bumped)
	children := ActiveTeamworkChildren(twRoot, nil, nil)
	if len(children) != 1 || children[0] != twAuditor {
		t.Fatalf("expected new depth-2 teamwork_victory_auditor %q to be detected immediately, got %v", twAuditor, children)
	}
}
