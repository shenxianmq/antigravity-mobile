package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalStoreFTS5Search(t *testing.T) {
	ctx := context.Background()
	results, err := SearchConversationsFTS5(ctx, "antigravity", 5)
	if err != nil {
		t.Logf("SearchConversationsFTS5 skipped/failed (possibly db not present in test env): %v", err)
		return
	}
	t.Logf("Found %d search results from FTS5", len(results))
	for i, r := range results {
		if r.CascadeID == "" {
			t.Errorf("result %d has empty CascadeID", i)
		}
	}

	// Verify query with special FTS5 syntax does not crash
	specialResults, err := SearchConversationsFTS5(ctx, `foo"bar* OR AND`, 5)
	if err != nil {
		t.Errorf("SearchConversationsFTS5 failed on special characters: %v", err)
	}
	t.Logf("Special characters query returned %d results safely", len(specialResults))
}

func TestFindPythonExecutable(t *testing.T) {
	pyBin, err := findPythonExecutable()
	if err != nil {
		t.Logf("findPythonExecutable returned: %v (no python installed on this machine)", err)
		return
	}
	if pyBin == "" {
		t.Fatal("expected non-empty pyBin")
	}
	// Verify that the found executable is valid and non-zero bytes
	if !isExecutableValid(pyBin) {
		t.Fatalf("expected executable %q to be valid (non-zero bytes)", pyBin)
	}
}

func TestSearchMatchRangeCanonicalJSONRoundTrip(t *testing.T) {
	// Property test: Marshaling MUST emit canonical startOffset/endOffsetExclusive (never start/end),
	// and Unmarshaling MUST preserve values on round-trip.
	orig := ConversationSearchResponse{
		Results: []ConversationSearchResult{
			{
				CascadeID:        "casc-1",
				Title:            "测试会话",
				Snippet:          "这是中文网关搜索高亮",
				MatchedStepIndex: 42,
				IsArchived:       true,
				SnippetMatchRanges: []SearchMatchRange{
					{StartOffset: 4, EndOffsetExclusive: 6},
					{StartOffset: 6, EndOffsetExclusive: 8},
				},
			},
		},
	}
	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	jsonStr := string(raw)
	if !strings.Contains(jsonStr, `"startOffset":4`) || !strings.Contains(jsonStr, `"endOffsetExclusive":6`) {
		t.Fatalf("expected canonical startOffset/endOffsetExclusive keys, got: %s", jsonStr)
	}
	if strings.Contains(jsonStr, `"start":`) || strings.Contains(jsonStr, `"end":`) {
		t.Fatalf("legacy start/end keys leaked into JSON: %s", jsonStr)
	}

	var decoded ConversationSearchResponse
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if len(decoded.Results) != 1 || len(decoded.Results[0].SnippetMatchRanges) != 2 {
		t.Fatalf("unexpected decoded results: %+v", decoded)
	}
	r0 := decoded.Results[0].SnippetMatchRanges[0]
	if r0.StartOffset != 4 || r0.EndOffsetExclusive != 6 {
		t.Fatalf("round-trip mismatch: got %+v", r0)
	}
	if !decoded.Results[0].IsArchived || decoded.Results[0].MatchedStepIndex != 42 {
		t.Fatalf("expected isArchived/matchedStepIndex preserved, got %+v", decoded.Results[0])
	}
}

func TestHandleSearchConversationsPreservesUpstreamOffsets(t *testing.T) {
	// Isolate HOME so local DB doesn't exist and upstream fallback runs.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	upstreamPayload := `{"results":[{"cascadeId":"casc-up-1","title":"Upstream Hit","snippet":"hello world","snippetMatchRanges":[{"startOffset":6,"endOffsetExclusive":11}],"matchedStepIndex":17},{"cascadeId":"casc-up-1","title":"Duplicate Chunk","snippet":"dup","snippetMatchRanges":[{"startOffset":0,"endOffsetExclusive":3}]}]}`
	rp := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(upstreamPayload))
	})
	p := &Proxy{}

	req := httptest.NewRequest(http.MethodPost, "/exa.language_server_pb.LanguageServerService/SearchConversations", strings.NewReader(`{"query":"world","limit":20}`))
	rec := httptest.NewRecorder()
	p.handleSearchConversations(rec, req, rp, req.URL.Path)

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"startOffset":6`) || !strings.Contains(body, `"endOffsetExclusive":11`) {
		t.Fatalf("upstream fallback corrupted match offsets: %s", body)
	}
	var resp ConversationSearchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if len(resp.Results) != 1 {
		t.Fatalf("expected upstream results deduplicated by cascadeId, got %d", len(resp.Results))
	}
}

func TestParseStepIndexAtByteOffset(t *testing.T) {
	offsets := `[[1,0],[4,12],[10,48],[25,180]]`
	cases := []struct {
		byteOff  int
		expected int
	}{
		{0, 1},
		{11, 1},
		{12, 4},
		{47, 4},
		{48, 10},
		{179, 10},
		{180, 25},
		{999, 25},
		{-1, 99},
	}
	for _, tc := range cases {
		got := parseStepIndexAtByteOffset(offsets, tc.byteOff, 99)
		if got != tc.expected {
			t.Errorf("byteOff=%d: got step %d, want %d", tc.byteOff, got, tc.expected)
		}
	}
}

func TestHybridSearchCJKAgentDedupAndExactStepOnRealSQLiteSchema(t *testing.T) {
	bin, _, err := findSQLiteExecutable()
	if err != nil {
		t.Skipf("sqlite3 CLI unavailable: %v", err)
	}
	dbPath := filepath.Join(t.TempDir(), "conversation_summaries.db")

	// Create exact production schema (unicode61 FTS5 + conversation_summaries).
	// Compute exact byte offsets for a multi-step UTF-8 conversation.
	userBody := "第一句无关内容\n第二句包含网关和docker配置"
	// Step 0 starts at byte 0; Step 14 starts right at "第二句..."
	step14Byte := strings.Index(userBody, "第二句")
	agentBody := "助手回复开头\n这里深度剖析旁路抽屉与黑屏根因"
	step27Byte := strings.Index(agentBody, "这里深度")

	schemaAndData := `
CREATE TABLE conversation_summaries (
  conversation_id TEXT PRIMARY KEY,
  title TEXT NOT NULL DEFAULT "",
  preview TEXT NOT NULL DEFAULT "",
  step_count INTEGER NOT NULL DEFAULT 0,
  last_modified_time DATETIME NOT NULL DEFAULT "",
  workspace_uris TEXT NOT NULL DEFAULT "",
  status TEXT NOT NULL DEFAULT ""
);
CREATE VIRTUAL TABLE conversations_fts USING fts5(
  conversation_id UNINDEXED,
  chunk_index UNINDEXED,
  chunk_first_step UNINDEXED,
  chunk_last_step UNINDEXED,
  last_modified_time UNINDEXED,
  step_count UNINDEXED,
  last_step_created_at UNINDEXED,
  archived UNINDEXED,
  user_step_byte_offsets UNINDEXED,
  agent_step_byte_offsets UNINDEXED,
  title,
  workspace,
  project,
  user_body,
  agent_body,
  tokenize = 'unicode61 remove_diacritics 2',
  prefix = '1 2 3'
);
`
	cmd := exec.Command(bin, dbPath, schemaAndData)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("init temp sqlite db failed: %v (%s)", err, string(out))
	}

	insertSQL := `
INSERT INTO conversation_summaries(conversation_id, title, preview, step_count, last_modified_time, workspace_uris, status) VALUES
  ('cid-cjk-multi', '容器部署记录', '预览', 30, '2026-12-07T09:00:00Z', '["file:///work/multigravity"]', 'IDLE'),
  ('cid-agent-only', '架构讨论', '预览2', 40, '2026-12-07T08:00:00Z', '["file:///work/multigravity"]', 'IDLE'),
  ('cid-archived', '旧版置顶图钉设计', '已归档历史记录', 15, '2026-12-01T08:00:00Z', '["file:///work/legacy"]', 'IDLE'),
  ('cid-summary-only', '尚未入FTS的新置顶对话', '刚创建的摘要', 2, '2026-12-07T10:00:00Z', '["file:///work/new"]', 'IDLE');

INSERT INTO conversations_fts(
  conversation_id, chunk_index, chunk_first_step, chunk_last_step, last_modified_time,
  step_count, last_step_created_at, archived, user_step_byte_offsets, agent_step_byte_offsets,
  title, workspace, project, user_body, agent_body
) VALUES
  ('cid-cjk-multi', 0, 0, 19, '2026-12-07T09:00:00Z', 30, '2026-12-07T09:00:00Z', 0,
   CAST('[[0,0],[14,` + jsonInt(step14Byte) + `]]' AS BLOB), CAST('[[1,0]]' AS BLOB),
   '容器部署记录', '/work/multigravity', 'multigravity', '` + userBody + `', '普通助手回复'),
  ('cid-cjk-multi', 1, 20, 29, '2026-12-07T09:00:00Z', 30, '2026-12-07T09:00:00Z', 0,
   CAST('[[20,0]]' AS BLOB), CAST('[[21,0]]' AS BLOB),
   '容器部署记录', '/work/multigravity', 'multigravity', '第二个分片也有网关和docker', '普通回复2'),
  ('cid-agent-only', 0, 0, 39, '2026-12-07T08:00:00Z', 40, '2026-12-07T08:00:00Z', 0,
   CAST('[[0,0]]' AS BLOB), CAST('[[1,0],[27,` + jsonInt(step27Byte) + `]]' AS BLOB),
   '架构讨论', '/work/multigravity', 'multigravity', '用户没有提到那个词', '` + agentBody + `'),
  ('cid-archived', 0, 0, 14, '2026-12-01T08:00:00Z', 15, '2026-12-01T08:00:00Z', 1,
   CAST('[[0,0]]' AS BLOB), CAST('[[1,0]]' AS BLOB),
   '旧版置顶图钉设计', '/work/legacy', 'legacy', '关于置顶颜色的讨论', '回复');
`
	if out, err := exec.Command(bin, dbPath, insertSQL).CombinedOutput(); err != nil {
		t.Fatalf("seed temp sqlite db failed: %v (%s)", err, string(out))
	}

	ctx := context.Background()

	// 1. Mid-sentence CJK + ASCII multi-term AND (order-independent) + deduplication + exact step index!
	resMulti, err := searchConversationsFromDB(ctx, dbPath, "docker 网关", 20)
	if err != nil {
		t.Fatalf("hybrid multi-term failed: %v", err)
	}
	if len(resMulti) != 1 || resMulti[0].CascadeID != "cid-cjk-multi" {
		t.Fatalf("expected 1 deduplicated hit cid-cjk-multi, got: %+v", resMulti)
	}
	if resMulti[0].MatchedStepIndex != 14 && resMulti[0].MatchedStepIndex != 20 {
		t.Fatalf("expected exact step index 14 or 20, got %d", resMulti[0].MatchedStepIndex)
	}
	if len(resMulti[0].SnippetMatchRanges) == 0 {
		t.Fatalf("expected non-empty Unicode scalar match ranges, got %+v", resMulti[0])
	}
	// Verify every range is valid Unicode scalar bounds inside Snippet.
	snipRunes := []rune(resMulti[0].Snippet)
	for _, mr := range resMulti[0].SnippetMatchRanges {
		if mr.StartOffset < 0 || mr.EndOffsetExclusive <= mr.StartOffset || mr.EndOffsetExclusive > len(snipRunes) {
			t.Fatalf("invalid scalar range %+v for snippet %q (len=%d)", mr, resMulti[0].Snippet, len(snipRunes))
		}
	}

	// 2. Agent-only mid-sentence CJK hit (unicode61 FTS5 completely misses "旁路抽屉" inside continuous Chinese!).
	resAgent, err := searchConversationsFromDB(ctx, dbPath, "旁路抽屉", 20)
	if err != nil {
		t.Fatalf("agent-only CJK search failed: %v", err)
	}
	if len(resAgent) != 1 || resAgent[0].CascadeID != "cid-agent-only" {
		t.Fatalf("expected agent-only hit cid-agent-only, got %+v", resAgent)
	}
	if resAgent[0].MatchSource != "agent" {
		t.Fatalf("expected matchSource=agent, got %q", resAgent[0].MatchSource)
	}
	if resAgent[0].MatchedStepIndex != 27 {
		t.Fatalf("expected exact step index 27 from agent_step_byte_offsets, got %d", resAgent[0].MatchedStepIndex)
	}
	if len(resAgent[0].SnippetMatchRanges) == 0 {
		t.Fatalf("expected agent snippet highlight ranges, got %+v", resAgent[0])
	}

	// 3. Archived hit + summaries-only (not yet in FTS) hit both returned, active ranked ahead of archived!
	resTop, err := searchConversationsFromDB(ctx, dbPath, "置顶", 20)
	if err != nil {
		t.Fatalf("archived + summaries search failed: %v", err)
	}
	if len(resTop) != 2 {
		t.Fatalf("expected 2 hits (summary-only + archived), got %d: %+v", len(resTop), resTop)
	}
	if resTop[0].CascadeID != "cid-summary-only" || resTop[0].IsArchived {
		t.Fatalf("expected active summary-only hit ranked first, got %+v", resTop[0])
	}
	if resTop[1].CascadeID != "cid-archived" || !resTop[1].IsArchived {
		t.Fatalf("expected archived hit second with isArchived=true, got %+v", resTop[1])
	}
}

func jsonInt(v int) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestFetchSummariesPreservesLastUserInputTimeAndLegacySchema(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI not installed")
	}

	// 1. Modern schema with last_user_input_time column
	modernDB := filepath.Join(t.TempDir(), "conversation_summaries.db")
	seedModern := `
CREATE TABLE conversation_summaries (
  conversation_id TEXT PRIMARY KEY,
  title TEXT NOT NULL DEFAULT "",
  preview TEXT NOT NULL DEFAULT "",
  step_count INTEGER NOT NULL DEFAULT 0,
  last_modified_time DATETIME NOT NULL,
  workspace_uris TEXT NOT NULL DEFAULT "[]",
  status TEXT NOT NULL DEFAULT "",
  parent_conversation_id TEXT NOT NULL DEFAULT "",
  nesting_depth INTEGER NOT NULL DEFAULT 0,
  last_user_input_time DATETIME NOT NULL DEFAULT ""
);
INSERT INTO conversation_summaries VALUES
  ('cid-a', 'A', 'prevA', 12, '2026-12-07T10:00:00Z', '[]', 'idle', '', 0, '2026-12-07T08:00:00Z'),
  ('cid-b', 'B', 'prevB', 5,  '2026-12-07T09:30:00Z', '[]', 'idle', '', 0, '2026-12-07T09:20:00Z');
`
	if out, err := exec.Command("sqlite3", modernDB, seedModern).CombinedOutput(); err != nil {
		t.Fatalf("seed modern db failed: %v (%s)", err, string(out))
	}

	pureRes, err := fetchSummariesViaPureGo(modernDB)
	if err != nil {
		t.Fatalf("fetchSummariesViaPureGo failed: %v", err)
	}
	if got, _ := pureRes["cid-a"]["lastUserInputTime"].(string); got != "2026-12-07T08:00:00Z" {
		t.Fatalf("pureGo cid-a lastUserInputTime = %q, want 2026-12-07T08:00:00Z", got)
	}
	if got, _ := pureRes["cid-b"]["lastUserInputTime"].(string); got != "2026-12-07T09:20:00Z" {
		t.Fatalf("pureGo cid-b lastUserInputTime = %q, want 2026-12-07T09:20:00Z", got)
	}

	cliRes, err := fetchSummariesViaSQLiteCLI(context.Background(), modernDB)
	if err != nil {
		t.Fatalf("fetchSummariesViaSQLiteCLI failed: %v", err)
	}
	if got, _ := cliRes["cid-a"]["lastUserInputTime"].(string); got != "2026-12-07T08:00:00Z" {
		t.Fatalf("sqlite3 CLI cid-a lastUserInputTime = %q, want 2026-12-07T08:00:00Z", got)
	}

	// 2. Legacy schema without last_user_input_time must still succeed cleanly
	legacyDB := filepath.Join(t.TempDir(), "conversation_summaries.db")
	seedLegacy := `
CREATE TABLE conversation_summaries (
  conversation_id TEXT PRIMARY KEY,
  title TEXT NOT NULL DEFAULT "",
  preview TEXT NOT NULL DEFAULT "",
  step_count INTEGER NOT NULL DEFAULT 0,
  last_modified_time DATETIME NOT NULL,
  workspace_uris TEXT NOT NULL DEFAULT "[]",
  status TEXT NOT NULL DEFAULT "",
  parent_conversation_id TEXT NOT NULL DEFAULT "",
  nesting_depth INTEGER NOT NULL DEFAULT 0
);
INSERT INTO conversation_summaries VALUES
  ('cid-legacy', 'Legacy', 'prev', 3, '2026-12-01T10:00:00Z', '[]', 'idle', '', 0);
`
	if out, err := exec.Command("sqlite3", legacyDB, seedLegacy).CombinedOutput(); err != nil {
		t.Fatalf("seed legacy db failed: %v (%s)", err, string(out))
	}
	if legacyPure, err := fetchSummariesViaPureGo(legacyDB); err != nil || len(legacyPure) != 1 {
		t.Fatalf("legacy pureGo failed: err=%v len=%d", err, len(legacyPure))
	}
	if legacyCLI, err := fetchSummariesViaSQLiteCLI(context.Background(), legacyDB); err != nil || len(legacyCLI) != 1 {
		t.Fatalf("legacy sqlite3 CLI failed: err=%v len=%d", err, len(legacyCLI))
	}
}

func TestSearchConversationsProtoCodecAndFilters(t *testing.T) {
	// Encode a realistic SearchConversationsRequest protobuf:
	// query = "右键 重命名" (field 1), limit = 50 (field 2), filters = { archived_only: true (f1), include_side_questions: true (f2) } (field 3)
	var filters []byte
	filters = appendSearchProtoVarintField(filters, 1, 1)
	filters = appendSearchProtoVarintField(filters, 2, 1)
	var reqWire []byte
	reqWire = appendSearchProtoStringField(reqWire, 1, "右键 重命名")
	reqWire = appendSearchProtoVarintField(reqWire, 2, 50)
	reqWire = appendSearchProtoBytesField(reqWire, 3, filters)

	decoded, ok := decodeSearchConversationsRequestProto(reqWire)
	if !ok {
		t.Fatal("decodeSearchConversationsRequestProto failed on valid wire input")
	}
	if decoded.Query != "右键 重命名" || decoded.Limit != 50 {
		t.Fatalf("unexpected decoded query/limit: %+v", decoded)
	}
	if decoded.Filters == nil || !decoded.Filters.ArchivedOnly || !decoded.Filters.IncludeSideQuestions {
		t.Fatalf("unexpected decoded filters: %+v", decoded.Filters)
	}

	// Verify SearchConversationsResponse protobuf encoding (regular hit + /btw side-question hit)
	results := []ConversationSearchResult{
		{
			CascadeID:          "cid-main-1",
			Title:              "工作区右键重命名",
			WorkspaceName:      "multigravity",
			LastModifiedTime:   "2026-12-08T01:30:00Z",
			Snippet:            "支持右键直接重命名工作区",
			SnippetMatchRanges: []SearchMatchRange{{StartOffset: 2, EndOffsetExclusive: 4}, {StartOffset: 6, EndOffsetExclusive: 9}},
			MatchSource:        "content",
			MatchedStepIndex:   12,
			IsArchived:         true,
		},
		{
			CascadeID:            "cid-side-1",
			Title:                "侧边问答",
			Snippet:              "右键菜单说明",
			SnippetMatchRanges:   []SearchMatchRange{{StartOffset: 0, EndOffsetExclusive: 2}},
			IsSideQuestion:       true,
			ParentConversationID: "cid-parent-9",
		},
	}
	encoded := encodeSearchConversationsResponseProto(results, splitSearchTerms("右键 重命名"))
	if len(encoded) == 0 {
		t.Fatal("expected non-empty encoded SearchConversationsResponse protobuf")
	}
	// Smoke-check key strings & side-question parent mapping appear intact on wire
	if !strings.Contains(string(encoded), "cid-main-1") || !strings.Contains(string(encoded), "工作区右键重命名") {
		t.Fatalf("encoded proto missing main conversation fields")
	}
	if !strings.Contains(string(encoded), "cid-parent-9") || !strings.Contains(string(encoded), "cid-side-1") {
		t.Fatalf("encoded proto missing side-question parent/child IDs")
	}
}
