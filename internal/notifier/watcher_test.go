package notifier

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"antigravity-mobile/internal/config"
	"antigravity-mobile/internal/inspector"
	"antigravity-mobile/internal/proxy"
	"antigravity-mobile/internal/testutil"
)

func TestWatcherStateTransitions(t *testing.T) {
	var mu sync.Mutex
	statusVal := "CASCADE_RUN_STATUS_IDLE"
	stepCountVal := 10

	// 1. Mock Antigravity Language Server upstream
	mockUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		curStatus := statusVal
		curSteps := stepCountVal
		mu.Unlock()

		if strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories") {
			w.Write([]byte(`{
				"trajectorySummaries": {
					"cas_test_1": {
						"summary": "State transition test session",
						"status": "` + curStatus + `",
						"stepCount": ` + jsonNumber(curSteps) + `,
						"lastModifiedTime": "2026-09-12T00:00:00Z"
					}
				}
			}`))
			return
		}

		if strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
			w.Write([]byte(`{
				"status": "` + curStatus + `",
				"trajectory": {
					"trajectoryId": "cas_test_1",
					"cascadeId": "cas_test_1",
					"steps": [
						{"type": "CORTEX_STEP_TYPE_USER_INPUT", "status": "CORTEX_STEP_STATUS_DONE"},
						{"type": "CORTEX_STEP_TYPE_PLANNER_RESPONSE", "status": "CORTEX_STEP_STATUS_DONE", "plannerResponse": {"response": "All done!"}}
					]
				}
			}`))
			return
		}

		http.NotFound(w, r)
	}))
	defer mockUpstream.Close()

	port := mockUpstream.Listener.Addr().(*net.TCPAddr).Port

	// 2. Setup Mock Push Sender
	sender := &mockSender{}

	// 3. Initialize Proxy and Notifier
	p := proxy.NewProxy(inspector.NewInspector(10 * time.Second))
	p.SetTestUpstream(port, "test-token")

	notif := NewNotifierWithSender(config.NotificationConfig{Enabled: true}, sender)
	watcher := NewWatcher(p, notif)

	// Step 1: Initial baseline sync with existing historical IDLE session
	running := watcher.scanOnce()
	if running != 0 {
		t.Errorf("expected 0 running tasks on baseline sync, got %d", running)
	}

	if sender.count.Load() != 0 {
		t.Errorf("expected 0 notifications on initial baseline sync, got %d", sender.count.Load())
	}

	// Step 2: Session transitions to RUNNING
	mu.Lock()
	statusVal = "CASCADE_RUN_STATUS_RUNNING"
	stepCountVal = 12
	mu.Unlock()

	running = watcher.scanOnce()
	if running != 1 {
		t.Errorf("expected 1 running task, got %d", running)
	}

	if sender.count.Load() != 0 {
		t.Errorf("expected 0 notifications while running without action, got %d", sender.count.Load())
	}

	// Wait for trajectory cache (250ms TTL) to expire so FetchTrajectoryDetails fetches the new IDLE state
	time.Sleep(300 * time.Millisecond)

	// Step 3: Session transitions from RUNNING -> IDLE (Task Completed!)
	mu.Lock()
	statusVal = "CASCADE_RUN_STATUS_IDLE"
	stepCountVal = 15
	mu.Unlock()

	running = watcher.scanOnce()
	if running != 0 {
		t.Errorf("expected 0 running tasks after completion, got %d", running)
	}

	if sender.count.Load() != 1 {
		t.Errorf("expected exactly 1 completion notification on RUNNING->IDLE transition, got %d", sender.count.Load())
	}

	// Step 4: Subsequent scan with session still IDLE (must not re-trigger!)
	running = watcher.scanOnce()
	if running != 0 {
		t.Errorf("expected 0 running tasks, got %d", running)
	}

	if sender.count.Load() != 1 {
		t.Errorf("expected still 1 notification after second idle scan, got %d", sender.count.Load())
	}
}

func TestWatcherTransitionalAndBackgroundTaskSuppression(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-time watcher polling test in short mode")
	}
	var mu sync.Mutex
	statusVal := "CASCADE_RUN_STATUS_RUNNING"
	stepCountVal := 20
	currentResp := "正在调用 ego-browser 刷新雪球有效会话并加载最新 WAF 凭证..."
	hasRunningTask := true

	mockUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		curStatus := statusVal
		curSteps := stepCountVal
		curResp := currentResp
		curRunning := hasRunningTask
		mu.Unlock()

		if strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories") {
			w.Write([]byte(`{
				"trajectorySummaries": {
					"cas_test_2": {
						"summary": "Transitional suppression test",
						"status": "` + curStatus + `",
						"stepCount": ` + jsonNumber(curSteps) + `,
						"lastModifiedTime": "2026-09-12T00:00:00Z"
					}
				}
			}`))
			return
		}

		if strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
			stepStatus := "CORTEX_STEP_STATUS_DONE"
			taskDetailsJSON := ""
			if curRunning {
				stepStatus = "CORTEX_STEP_STATUS_RUNNING"
				taskDetailsJSON = `, "taskDetails": {"id": "task-238", "description": "ego-browser nodejs -e '...'"} `
			}

			w.Write([]byte(`{
				"status": "` + curStatus + `",
				"trajectory": {
					"trajectoryId": "cas_test_2",
					"cascadeId": "cas_test_2",
					"steps": [
						{"type": "CORTEX_STEP_TYPE_USER_INPUT", "status": "CORTEX_STEP_STATUS_DONE"},
						{"type": "CORTEX_STEP_TYPE_RUN_COMMAND", "status": "` + stepStatus + `"` + taskDetailsJSON + `},
						{"type": "CORTEX_STEP_TYPE_PLANNER_RESPONSE", "status": "CORTEX_STEP_STATUS_DONE", "plannerResponse": {"response": "` + curResp + `"}}
					]
				}
			}`))
			return
		}

		http.NotFound(w, r)
	}))
	defer mockUpstream.Close()

	port := mockUpstream.Listener.Addr().(*net.TCPAddr).Port

	sender := &mockSender{}

	p := proxy.NewProxy(inspector.NewInspector(10 * time.Second))
	p.SetTestUpstream(port, "test-token")

	notif := NewNotifierWithSender(config.NotificationConfig{Enabled: true}, sender)
	watcher := NewWatcher(p, notif)

	// Step 1: Baseline sync
	watcher.scanOnce()

	// Step 2: Transition from RUNNING -> IDLE while background task is still RUNNING and message is transitional
	time.Sleep(300 * time.Millisecond) // expire cache
	mu.Lock()
	statusVal = "CASCADE_RUN_STATUS_IDLE"
	stepCountVal = 21
	mu.Unlock()

	running := watcher.scanOnce()
	if running == 0 {
		t.Errorf("expected runningCount > 0 due to active background task, got %d", running)
	}

	// Verify notification was SUPPRESSED!
	if sender.count.Load() != 0 {
		t.Errorf("expected 0 notifications while background task is running, got %d", sender.count.Load())
	}

	// Step 3: Background task completes! Agent wakes up and provides final response
	time.Sleep(300 * time.Millisecond) // expire cache
	mu.Lock()
	hasRunningTask = false
	currentResp = "数据已更新完毕，共扫描 50 个组合，其中 3 个净值发生变化。"
	stepCountVal = 23
	mu.Unlock()

	running = watcher.scanOnce()
	if running != 0 {
		t.Errorf("expected runningCount == 0 after real completion, got %d", running)
	}

	// Verify notification was DELIVERED upon genuine completion!
	if sender.count.Load() != 1 {
		t.Errorf("expected exactly 1 notification upon genuine completion, got %d", sender.count.Load())
	}

	// Step 4: Next scan tick (session still IDLE) must not duplicate
	running = watcher.scanOnce()
	if sender.count.Load() != 1 {
		t.Errorf("expected still 1 notification, got %d", sender.count.Load())
	}
}

func jsonNumber(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestWatcherTransientFetchFailureRetry(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-time watcher retry polling test in short mode")
	}
	var mu sync.Mutex
	statusVal := "CASCADE_RUN_STATUS_RUNNING"
	stepCountVal := 5
	fetchFailCount := 1 // Simulate 1 transient failure on trajectory fetch

	mockUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		curStatus := statusVal
		curSteps := stepCountVal
		fail := fetchFailCount > 0
		if strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") && fail {
			fetchFailCount--
			mu.Unlock()
			http.Error(w, "transient error", http.StatusInternalServerError)
			return
		}
		mu.Unlock()

		if strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories") {
			w.Write([]byte(`{
				"trajectorySummaries": {
					"cas_retry_1": {
						"summary": "Retry test session",
						"status": "` + curStatus + `",
						"stepCount": ` + jsonNumber(curSteps) + `,
						"lastModifiedTime": "2026-09-12T00:00:00Z"
					}
				}
			}`))
			return
		}

		if strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
			w.Write([]byte(`{
				"status": "` + curStatus + `",
				"trajectory": {
					"trajectoryId": "cas_retry_1",
					"cascadeId": "cas_retry_1",
					"steps": [
						{"type": "CORTEX_STEP_TYPE_USER_INPUT", "status": "CORTEX_STEP_STATUS_DONE"},
						{"type": "CORTEX_STEP_TYPE_PLANNER_RESPONSE", "status": "CORTEX_STEP_STATUS_DONE", "plannerResponse": {"response": "Success after retry!"}}
					]
				}
			}`))
			return
		}

		http.NotFound(w, r)
	}))
	defer mockUpstream.Close()

	port := mockUpstream.Listener.Addr().(*net.TCPAddr).Port

	sender := &mockSender{}

	p := proxy.NewProxy(inspector.NewInspector(10 * time.Second))
	p.SetTestUpstream(port, "test-token")

	notif := NewNotifierWithSender(config.NotificationConfig{Enabled: true}, sender)
	watcher := NewWatcher(p, notif)

	// Step 1: Baseline sync with RUNNING
	watcher.scanOnce()

	// Step 2: Transition from RUNNING -> IDLE, but first fetch will fail
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	statusVal = "CASCADE_RUN_STATUS_IDLE"
	stepCountVal = 6
	mu.Unlock()

	// First scan tick: fetch fails!
	watcher.scanOnce()

	if sender.count.Load() != 0 {
		t.Errorf("expected 0 notifications on failed fetch, got %d", sender.count.Load())
	}

	// Second scan tick: fetch succeeds! Notification MUST be delivered!
	time.Sleep(300 * time.Millisecond)
	watcher.scanOnce()

	if sender.count.Load() != 1 {
		t.Errorf("expected 1 notification delivered after retry, got %d", sender.count.Load())
	}
}

func TestWatcherQueueFullRetainsStateForRetry(t *testing.T) {
	var mu sync.Mutex
	statusVal := "CASCADE_RUN_STATUS_RUNNING"
	stepCountVal := 4

	mockUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		curStatus := statusVal
		curSteps := stepCountVal
		mu.Unlock()

		if strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories") {
			_, _ = w.Write([]byte(`{"trajectorySummaries":{"cas_qfull":{"summary":"Queue Full Test","status":"` + curStatus + `","stepCount":` + jsonNumber(curSteps) + `}}}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
			_, _ = w.Write([]byte(`{"status":"` + curStatus + `","trajectory":{"trajectoryId":"cas_qfull","cascadeId":"cas_qfull","steps":[{"type":"CORTEX_STEP_TYPE_PLANNER_RESPONSE","status":"CORTEX_STEP_STATUS_DONE","plannerResponse":{"response":"Finished!"}}]}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer mockUpstream.Close()

	port := mockUpstream.Listener.Addr().(*net.TCPAddr).Port
	sender := &mockSender{}
	p := proxy.NewProxy(inspector.NewInspector(10 * time.Second))
	p.SetTestUpstream(port, "test-token")
	notif := NewNotifierWithSender(config.NotificationConfig{Enabled: true}, sender)
	watcher := NewWatcher(p, notif)

	// Baseline sync while RUNNING
	watcher.scanOnce()

	// Simulate alertCh saturated (capacity 1, already occupied)
	fullCh := make(chan func(), 1)
	fullCh <- func() {}
	watcher.mu.Lock()
	watcher.alertCh = fullCh
	watcher.mu.Unlock()

	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	statusVal = "CASCADE_RUN_STATUS_IDLE"
	stepCountVal = 6
	mu.Unlock()

	// Scan while queue is full -> must keep runningCount > 0 and NOT lose the transition!
	if running := watcher.scanOnce(); running == 0 {
		t.Fatalf("expected runningCount > 0 when transition alert was deferred due to full queue")
	}

	// Drain queue and run next tick -> completion alert must now enqueue and deliver!
	<-fullCh
	watcher.scanOnce()
	fn := <-fullCh
	fn()

	if sender.count.Load() != 1 {
		t.Fatalf("expected deferred completion notification to succeed on retry tick, got %d", sender.count.Load())
	}
}

func TestWatcherIdleSince(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-time watcher idle-since polling test in short mode")
	}
	var mu sync.Mutex
	statusVal := "CASCADE_RUN_STATUS_IDLE"
	stepCountVal := 2

	mockUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		curStatus := statusVal
		curSteps := stepCountVal
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories") {
			w.Write([]byte(`{
				"trajectorySummaries": {
					"cas_idle_track": {
						"summary": "Idle tracking test",
						"status": "` + curStatus + `",
						"stepCount": ` + jsonNumber(curSteps) + `,
						"lastModifiedTime": "2026-09-12T00:00:00Z"
					}
				}
			}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
			w.Write([]byte(`{
				"status": "` + curStatus + `",
				"trajectory": {
					"trajectoryId": "cas_idle_track",
					"cascadeId": "cas_idle_track",
					"steps": [
						{"type": "CORTEX_STEP_TYPE_USER_INPUT", "status": "CORTEX_STEP_STATUS_DONE"},
						{"type": "CORTEX_STEP_TYPE_PLANNER_RESPONSE", "status": "CORTEX_STEP_STATUS_DONE", "plannerResponse": {"response": "done"}}
					]
				}
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer mockUpstream.Close()

	port := mockUpstream.Listener.Addr().(*net.TCPAddr).Port
	p := proxy.NewProxy(inspector.NewInspector(10 * time.Second))
	p.SetTestUpstream(port, "test-token")
	notif := NewNotifierWithSender(config.NotificationConfig{Enabled: true}, &mockSender{})
	watcher := NewWatcher(p, notif)

	// Before initial sync, host idle status must be unknown (false).
	if _, ok := watcher.IdleSince(); ok {
		t.Fatal("IdleSince must be false before initial sync")
	}

	// Initial sync with IDLE session -> now confirmed idle.
	watcher.scanOnce()
	since1, ok := watcher.IdleSince()
	if !ok || since1.IsZero() {
		t.Fatalf("expected valid IdleSince after idle initial sync, got (%v, %v)", since1, ok)
	}

	// Transition to RUNNING -> must report not idle.
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	statusVal = "CASCADE_RUN_STATUS_RUNNING"
	stepCountVal = 3
	mu.Unlock()
	watcher.scanOnce()
	if _, ok := watcher.IdleSince(); ok {
		t.Fatal("IdleSince must be false while a session is RUNNING")
	}

	// Transition back to IDLE -> IdleSince must advance past since1.
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	statusVal = "CASCADE_RUN_STATUS_IDLE"
	stepCountVal = 4
	mu.Unlock()
	watcher.scanOnce()
	since2, ok := watcher.IdleSince()
	if !ok || !since2.After(since1) {
		t.Fatalf("expected IdleSince to advance after activity ended: since1=%v since2=%v ok=%v", since1, since2, ok)
	}
}

func TestWatcherActivityChangeCallback(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-time watcher activity callback test in short mode")
	}
	var mu sync.Mutex
	statusVal := "CASCADE_RUN_STATUS_IDLE"
	stepCountVal := 2

	mockUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		curStatus := statusVal
		curSteps := stepCountVal
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories") {
			w.Write([]byte(`{
				"trajectorySummaries": {
					"cas_power_cb": {
						"summary": "Power guard callback test",
						"status": "` + curStatus + `",
						"stepCount": ` + jsonNumber(curSteps) + `,
						"lastModifiedTime": "2026-09-12T00:00:00Z"
					}
				}
			}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
			w.Write([]byte(`{
				"status": "` + curStatus + `",
				"trajectory": {
					"trajectoryId": "cas_power_cb",
					"cascadeId": "cas_power_cb",
					"steps": [
						{"type": "CORTEX_STEP_TYPE_USER_INPUT", "status": "CORTEX_STEP_STATUS_DONE"},
						{"type": "CORTEX_STEP_TYPE_PLANNER_RESPONSE", "status": "CORTEX_STEP_STATUS_DONE", "plannerResponse": {"response": "done"}}
					]
				}
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer mockUpstream.Close()

	port := mockUpstream.Listener.Addr().(*net.TCPAddr).Port
	p := proxy.NewProxy(inspector.NewInspector(10 * time.Second))
	p.SetTestUpstream(port, "test-token")
	notif := NewNotifierWithSender(config.NotificationConfig{Enabled: false}, &mockSender{})
	watcher := NewWatcher(p, notif)

	var states []bool
	watcher.SetOnActivityChange(func(active bool) {
		states = append(states, active)
	})

	// 1. Initial sync while IDLE -> false
	watcher.scanOnce()
	// 2. Session becomes RUNNING -> true
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	statusVal = "CASCADE_RUN_STATUS_RUNNING"
	stepCountVal = 3
	mu.Unlock()
	watcher.scanOnce()
	// 3. Session returns to IDLE -> false
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	statusVal = "CASCADE_RUN_STATUS_IDLE"
	stepCountVal = 4
	mu.Unlock()
	watcher.scanOnce()

	if len(states) != 3 || states[0] != false || states[1] != true || states[2] != false {
		t.Fatalf("unexpected activity callback sequence: %v, want [false true false]", states)
	}
}

func TestWatcherActivityChange_StalePriorTurnRunningStep(t *testing.T) {
	var mu sync.Mutex
	statusVal := "CASCADE_RUN_STATUS_IDLE"
	stepCountVal := 3

	mockUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		curStatus := statusVal
		curSteps := stepCountVal
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories") {
			w.Write([]byte(`{
				"trajectorySummaries": {
					"cas_stale_turn": {
						"summary": "Stale prior turn running step",
						"status": "` + curStatus + `",
						"stepCount": ` + jsonNumber(curSteps) + `,
						"lastModifiedTime": "2026-12-01T00:00:00Z"
					}
				}
			}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
			w.Write([]byte(`{
				"status": "` + curStatus + `",
				"trajectory": {
					"trajectoryId": "cas_stale_turn",
					"cascadeId": "cas_stale_turn",
					"steps": [
						{"type": "CORTEX_STEP_TYPE_USER_INPUT", "status": "CORTEX_STEP_STATUS_DONE", "userInput": {"userResponse": "Turn 1"}},
						{"type": "CORTEX_STEP_TYPE_RUN_COMMAND", "status": "CORTEX_STEP_STATUS_RUNNING", "taskDetails": {"id": "cas_stale_turn/task-old", "description": "old cmd"}},
						{"type": "CORTEX_STEP_TYPE_USER_INPUT", "status": "CORTEX_STEP_STATUS_DONE", "userInput": {"userResponse": "Turn 2"}},
						{"type": "CORTEX_STEP_TYPE_PLANNER_RESPONSE", "status": "CORTEX_STEP_STATUS_DONE", "plannerResponse": {"response": "本轮已全部完成。"}}
					]
				}
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer mockUpstream.Close()

	port := mockUpstream.Listener.Addr().(*net.TCPAddr).Port
	sender := &mockSender{}
	p := proxy.NewProxy(inspector.NewInspector(10 * time.Second))
	p.SetTestUpstream(port, "test-token")
	notif := NewNotifierWithSender(config.NotificationConfig{Enabled: true}, sender)
	watcher := NewWatcher(p, notif)

	curTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	watcher.nowFunc = func() time.Time { return curTime }

	var states []bool
	watcher.SetOnActivityChange(func(active bool) {
		states = append(states, active)
	})

	// 1. Baseline sync while IDLE -> false
	watcher.scanOnce()

	// 2. Session becomes RUNNING -> true
	curTime = curTime.Add(time.Minute)
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	statusVal = "CASCADE_RUN_STATUS_RUNNING"
	stepCountVal = 4
	mu.Unlock()
	watcher.scanOnce()

	// 3. Session returns to IDLE with stale prior-turn RUNNING step -> must release activity (false)
	curTime = curTime.Add(time.Minute)
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	statusVal = "CASCADE_RUN_STATUS_IDLE"
	stepCountVal = 5
	mu.Unlock()
	watcher.scanOnce()

	if len(states) != 3 || states[0] != false || states[1] != true || states[2] != false {
		t.Fatalf("unexpected activity callback sequence: %v, want [false true false]", states)
	}
	if sender.count.Load() != 1 {
		t.Fatalf("expected 1 completion notification, got %d", sender.count.Load())
	}
}

func TestWatcherWaitingBackgroundTextTimeout(t *testing.T) {
	var mu sync.Mutex
	statusVal := "CASCADE_RUN_STATUS_IDLE"
	stepCountVal := 2

	mockUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		curStatus := statusVal
		curSteps := stepCountVal
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories") {
			w.Write([]byte(`{
				"trajectorySummaries": {
					"cas_bg_text_ttl": {
						"summary": "Text wait TTL test",
						"status": "` + curStatus + `",
						"stepCount": ` + jsonNumber(curSteps) + `,
						"lastModifiedTime": "2026-12-01T00:00:00Z"
					}
				}
			}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
			w.Write([]byte(`{
				"status": "` + curStatus + `",
				"trajectory": {
					"trajectoryId": "cas_bg_text_ttl",
					"cascadeId": "cas_bg_text_ttl",
					"steps": [
						{"type": "CORTEX_STEP_TYPE_USER_INPUT", "status": "CORTEX_STEP_STATUS_DONE"},
						{"type": "CORTEX_STEP_TYPE_PLANNER_RESPONSE", "status": "CORTEX_STEP_STATUS_DONE", "plannerResponse": {"response": "正在等待后台结果返回..."}}
					]
				}
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer mockUpstream.Close()

	port := mockUpstream.Listener.Addr().(*net.TCPAddr).Port
	sender := &mockSender{}
	p := proxy.NewProxy(inspector.NewInspector(10 * time.Second))
	p.SetTestUpstream(port, "test-token")
	notif := NewNotifierWithSender(config.NotificationConfig{Enabled: true}, sender)

	liveEndCount := 0
	notif.EnableHubRelay(nil, func(*proxy.TrajectoryDetails) {}, func(cascadeID, title, state string, totalSteps int) {
		liveEndCount++
	})

	watcher := NewWatcher(p, notif)
	curTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	watcher.nowFunc = func() time.Time { return curTime }

	var states []bool
	watcher.SetOnActivityChange(func(active bool) {
		states = append(states, active)
	})

	// 1. Baseline sync -> false
	watcher.scanOnce()

	// 2. RUNNING -> true
	curTime = curTime.Add(time.Minute)
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	statusVal = "CASCADE_RUN_STATUS_RUNNING"
	stepCountVal = 3
	mu.Unlock()
	watcher.scanOnce()

	// 3. RUNNING -> IDLE with "正在等待..." -> enters waitingForBackground -> true
	curTime = curTime.Add(time.Minute)
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	statusVal = "CASCADE_RUN_STATUS_IDLE"
	stepCountVal = 4
	mu.Unlock()
	if running := watcher.scanOnce(); running != 1 {
		t.Fatalf("expected runningCount=1 when entering heuristic waitingForBackground, got %d", running)
	}

	// 4. Advance 5 minutes (below 10m TTL) -> still waiting -> true
	curTime = curTime.Add(5 * time.Minute)
	if running := watcher.scanOnce(); running != 1 {
		t.Fatalf("expected runningCount=1 after 5m without progress, got %d", running)
	}

	// 5. Advance another 5 minutes (total 10m >= defaultBgTextWaitTTL) -> exits waiting -> false
	curTime = curTime.Add(5 * time.Minute)
	if running := watcher.scanOnce(); running != 0 {
		t.Fatalf("expected runningCount=0 after 10m heuristic timeout, got %d", running)
	}

	want := []bool{false, true, true, true, false}
	if len(states) != len(want) {
		t.Fatalf("unexpected activity sequence length: got %v, want %v", states, want)
	}
	for i := range want {
		if states[i] != want[i] {
			t.Fatalf("states[%d] = %v, want %v (full: %v)", i, states[i], want[i], states)
		}
	}
	if _, ok := watcher.IdleSince(); !ok {
		t.Fatalf("expected IdleSince() to report idle after waitingForBackground timeout")
	}
	if liveEndCount != 1 {
		t.Fatalf("expected EmitLiveEnd called once on timeout, got %d", liveEndCount)
	}
}

func TestWatcherWaitingBackgroundMaxTimeout(t *testing.T) {
	var mu sync.Mutex
	statusVal := "CASCADE_RUN_STATUS_IDLE"
	stepCountVal := 2

	mockUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		curStatus := statusVal
		curSteps := stepCountVal
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories") {
			w.Write([]byte(`{
				"trajectorySummaries": {
					"cas_bg_max_ttl": {
						"summary": "Max wait TTL test",
						"status": "` + curStatus + `",
						"stepCount": ` + jsonNumber(curSteps) + `,
						"lastModifiedTime": "2026-12-01T00:00:00Z"
					}
				}
			}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
			w.Write([]byte(`{
				"status": "` + curStatus + `",
				"trajectory": {
					"trajectoryId": "cas_bg_max_ttl",
					"cascadeId": "cas_bg_max_ttl",
					"steps": [
						{"type": "CORTEX_STEP_TYPE_USER_INPUT", "status": "CORTEX_STEP_STATUS_DONE"},
						{"type": "CORTEX_STEP_TYPE_RUN_COMMAND", "status": "CORTEX_STEP_STATUS_RUNNING", "taskDetails": {"id": "cas_bg_max_ttl/task-1", "description": "long build"}}
					]
				}
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer mockUpstream.Close()

	port := mockUpstream.Listener.Addr().(*net.TCPAddr).Port
	sender := &mockSender{}
	p := proxy.NewProxy(inspector.NewInspector(10 * time.Second))
	p.SetTestUpstream(port, "test-token")
	notif := NewNotifierWithSender(config.NotificationConfig{Enabled: true}, sender)
	watcher := NewWatcher(p, notif)

	curTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	watcher.nowFunc = func() time.Time { return curTime }

	var states []bool
	watcher.SetOnActivityChange(func(active bool) {
		states = append(states, active)
	})

	// 1. Baseline sync -> false
	watcher.scanOnce()

	// 2. RUNNING -> true
	curTime = curTime.Add(time.Minute)
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	statusVal = "CASCADE_RUN_STATUS_RUNNING"
	stepCountVal = 3
	mu.Unlock()
	watcher.scanOnce()

	// 3. RUNNING -> IDLE with active non-daemon RunningTask -> enters waitingForBackground -> true
	curTime = curTime.Add(time.Minute)
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	statusVal = "CASCADE_RUN_STATUS_IDLE"
	stepCountVal = 4
	mu.Unlock()
	if running := watcher.scanOnce(); running != 1 {
		t.Fatalf("expected runningCount=1 when entering concrete waitingForBackground, got %d", running)
	}

	// 4. Advance 30 minutes (past 10m heuristic TTL, below 2h max TTL) -> must stay active -> true
	curTime = curTime.Add(30 * time.Minute)
	if running := watcher.scanOnce(); running != 1 {
		t.Fatalf("expected runningCount=1 after 30m with active task, got %d", running)
	}

	// 5. Advance to 2 hours total with zero progress -> exits waitingForBackground -> false
	curTime = curTime.Add(90 * time.Minute)
	if running := watcher.scanOnce(); running != 0 {
		t.Fatalf("expected runningCount=0 after 2h max wait timeout, got %d", running)
	}

	want := []bool{false, true, true, true, false}
	if len(states) != len(want) {
		t.Fatalf("unexpected activity sequence length: got %v, want %v", states, want)
	}
	for i := range want {
		if states[i] != want[i] {
			t.Fatalf("states[%d] = %v, want %v (full: %v)", i, states[i], want[i], states)
		}
	}
	if _, ok := watcher.IdleSince(); !ok {
		t.Fatalf("expected IdleSince() to report idle after 2h max timeout")
	}
}

func TestWatcherTeamworkExecutionSuppression(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MGY_ANTIGRAVITY_DATA_DIR", filepath.Join(home, ".gemini", "antigravity"))

	writeSub := func(owner, child, typeName, state string) {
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
				"role":     "Role",
			},
		}
		data, _ := json.Marshal(payload)
		if err := os.WriteFile(filepath.Join(dir, child+".json"), data, 0644); err != nil {
			t.Fatalf("write subagent: %v", err)
		}
	}

	rootID := "tw-watch-root"
	d1ID := "tw-watch-d1"
	orchID := "tw-watch-orch"
	writeSub(rootID, d1ID, "teamwork", "SUBAGENT_STATE_ALIVE")
	writeSub(d1ID, orchID, "teamwork_orchestrator", "SUBAGENT_STATE_ALIVE")

	var mu sync.Mutex
	rootStatus := "CASCADE_RUN_STATUS_RUNNING"
	stepCount := 24
	respText := "公子，Round 1 阶段进展：\n\n- **全仓摸底完成**：已定位 5 个 P1 候选\n- **进入并行修复**：后端与前端双轨推进中"

	mockUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		curStatus := rootStatus
		curSteps := stepCount
		curResp := respText
		mu.Unlock()

		if strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories") {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"trajectorySummaries": map[string]interface{}{
					rootID: map[string]interface{}{
						"summary":                         "Teamwork 多轮封版审查",
						"status":                          curStatus,
						"latestExecutorTerminationReason": "EXECUTOR_TERMINATION_REASON_NO_TOOL_CALL",
						"stepCount":                       curSteps,
						"lastModifiedTime":                "2026-12-03T19:20:00Z",
					},
					d1ID: map[string]interface{}{
						"summary":          "Teamwork Coordinator",
						"status":           "CASCADE_RUN_STATUS_IDLE",
						"stepCount":        50,
						"lastModifiedTime": "2026-12-03T19:20:00Z",
						"trajectoryMetadata": map[string]interface{}{
							"parentConversationId": rootID,
							"rootConversationId":   rootID,
							"nestingDepth":         1,
						},
					},
				},
			})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"status": curStatus,
				"trajectory": map[string]interface{}{
					"trajectoryId": rootID,
					"cascadeId":    rootID,
					"steps": []map[string]interface{}{
						{"type": "CORTEX_STEP_TYPE_USER_INPUT", "status": "CORTEX_STEP_STATUS_DONE"},
						{
							"type":            "CORTEX_STEP_TYPE_PLANNER_RESPONSE",
							"status":          "CORTEX_STEP_STATUS_DONE",
							"plannerResponse": map[string]interface{}{"response": curResp},
						},
					},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer mockUpstream.Close()

	port := mockUpstream.Listener.Addr().(*net.TCPAddr).Port
	sender := &mockSender{}
	p := proxy.NewProxy(inspector.NewInspector(10 * time.Second))
	p.SetTestUpstream(port, "test-token")
	notif := NewNotifierWithSender(config.NotificationConfig{Enabled: true}, sender)
	watcher := NewWatcher(p, notif)

	// 1. Baseline sync (root RUNNING)
	watcher.scanOnce()

	// 2. Root forwards multi-bullet progress report and goes IDLE while orchestrator is ALIVE (even though all summaries are IDLE)
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	rootStatus = "CASCADE_RUN_STATUS_IDLE"
	stepCount = 26
	mu.Unlock()

	if running := watcher.scanOnce(); running == 0 {
		t.Fatalf("expected runningCount > 0 while teamwork_orchestrator is ALIVE, got %d", running)
	}
	if sender.count.Load() != 0 {
		t.Fatalf("expected 0 completion notifications while teamwork is running, got %d", sender.count.Load())
	}

	// 3. Teamwork finishes: orchestrator transitions to KILLED and final summary arrives -> delivers exactly 1 completion notification
	writeSub(d1ID, orchID, "teamwork_orchestrator", "SUBAGENT_STATE_KILLED")
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	stepCount = 30
	respText = "公子，全部多轮封版审查与验收已顺利完成：\n\n- 全部单测通过\n- 已达封版标准"
	mu.Unlock()

	if running := watcher.scanOnce(); running != 0 {
		t.Fatalf("expected runningCount == 0 after teamwork_orchestrator KILLED, got %d", running)
	}
	if sender.count.Load() != 1 {
		t.Fatalf("expected exactly 1 completion notification after genuine teamwork finish, got %d", sender.count.Load())
	}
}

func TestWatcherSuppressesCanceledRunAndChildSubagentCompletion(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-time watcher suppression test in short mode")
	}
	t.Run("canceled_run_emits_no_completion_or_failure_push", func(t *testing.T) {
		var mu sync.Mutex
		statusVal := "CASCADE_RUN_STATUS_IDLE"
		stepCountVal := 4
		failDetailFetch := false

		mockUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			mu.Lock()
			curStatus := statusVal
			curSteps := stepCountVal
			shouldFail := failDetailFetch
			mu.Unlock()

			if strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories") {
				_, _ = w.Write([]byte(`{
					"trajectorySummaries": {
						"cas_cancel_1": {
							"summary": "Cancel test",
							"status": "` + curStatus + `",
							"stepCount": ` + jsonNumber(curSteps) + `,
							"lastModifiedTime": "2026-12-04T00:00:00Z"
						}
					}
				}`))
				return
			}
			if strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
				if shouldFail {
					http.Error(w, "upstream busy", http.StatusServiceUnavailable)
					return
				}
				_, _ = w.Write([]byte(`{
					"status": "` + curStatus + `",
					"trajectory": {
						"trajectoryId": "cas_cancel_1",
						"cascadeId": "cas_cancel_1",
						"steps": [
							{"type": "CORTEX_STEP_TYPE_USER_INPUT", "status": "CORTEX_STEP_STATUS_DONE"},
							{"type": "CORTEX_STEP_TYPE_PLANNER_RESPONSE", "status": "CORTEX_STEP_STATUS_DONE", "plannerResponse": {"response": "Stopped"}}
						]
					}
				}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer mockUpstream.Close()

		port := mockUpstream.Listener.Addr().(*net.TCPAddr).Port
		sender := &mockSender{}
		p := proxy.NewProxy(inspector.NewInspector(10 * time.Second))
		p.SetTestUpstream(port, "test-token")
		notif := NewNotifierWithSender(config.NotificationConfig{Enabled: true}, sender)
		watcher := NewWatcher(p, notif)

		// Baseline sync -> RUNNING -> CANCELED (normal details path)
		watcher.scanOnce()
		time.Sleep(300 * time.Millisecond)
		mu.Lock()
		statusVal = "CASCADE_RUN_STATUS_RUNNING"
		stepCountVal = 6
		mu.Unlock()
		watcher.scanOnce()
		time.Sleep(300 * time.Millisecond)
		mu.Lock()
		statusVal = "CASCADE_RUN_STATUS_CANCELED"
		stepCountVal = 6
		mu.Unlock()
		watcher.scanOnce()

		if sender.count.Load() != 0 {
			t.Fatalf("expected 0 pushes on RUNNING->CANCELED transition, got %d", sender.count.Load())
		}

		// Second cycle: RUNNING -> CANCELED while detail fetch fails 4 times (retry exhaustion path)
		time.Sleep(300 * time.Millisecond)
		mu.Lock()
		statusVal = "CASCADE_RUN_STATUS_RUNNING"
		stepCountVal = 8
		failDetailFetch = false
		mu.Unlock()
		watcher.scanOnce()
		time.Sleep(300 * time.Millisecond)
		mu.Lock()
		statusVal = "CASCADE_RUN_STATUS_CANCELED"
		failDetailFetch = true
		mu.Unlock()
		for i := 0; i < 5; i++ {
			watcher.scanOnce()
		}
		if sender.count.Load() != 0 {
			t.Fatalf("expected 0 pushes on retry-exhausted CANCELED transition, got %d", sender.count.Load())
		}
	})

	t.Run("child_subagent_completion_emits_no_top_level_push", func(t *testing.T) {
		var mu sync.Mutex
		statusVal := "CASCADE_RUN_STATUS_IDLE"
		stepCountVal := 2

		mockUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			mu.Lock()
			curStatus := statusVal
			curSteps := stepCountVal
			mu.Unlock()

			if strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories") {
				_, _ = w.Write([]byte(`{
					"trajectorySummaries": {
						"cas_child_1": {
							"summary": "Child subagent",
							"status": "` + curStatus + `",
							"stepCount": ` + jsonNumber(curSteps) + `,
							"lastModifiedTime": "2026-12-04T00:00:00Z"
						}
					}
				}`))
				return
			}
			if strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
				_, _ = w.Write([]byte(`{
					"status": "` + curStatus + `",
					"trajectory": {
						"trajectoryId": "cas_child_1",
						"cascadeId": "cas_child_1",
						"metadata": {"parentConversationId": "cas_parent_root"},
						"steps": [
							{"type": "CORTEX_STEP_TYPE_USER_INPUT", "status": "CORTEX_STEP_STATUS_DONE"},
							{"type": "CORTEX_STEP_TYPE_PLANNER_RESPONSE", "status": "CORTEX_STEP_STATUS_DONE", "plannerResponse": {"response": "Child done"}}
						]
					}
				}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer mockUpstream.Close()

		port := mockUpstream.Listener.Addr().(*net.TCPAddr).Port
		sender := &mockSender{}
		p := proxy.NewProxy(inspector.NewInspector(10 * time.Second))
		p.SetTestUpstream(port, "test-token")
		notif := NewNotifierWithSender(config.NotificationConfig{Enabled: true}, sender)
		watcher := NewWatcher(p, notif)

		watcher.scanOnce()
		time.Sleep(300 * time.Millisecond)
		mu.Lock()
		statusVal = "CASCADE_RUN_STATUS_RUNNING"
		stepCountVal = 3
		mu.Unlock()
		watcher.scanOnce()
		time.Sleep(300 * time.Millisecond)
		mu.Lock()
		statusVal = "CASCADE_RUN_STATUS_IDLE"
		stepCountVal = 4
		mu.Unlock()
		watcher.scanOnce()

		if sender.count.Load() != 0 {
			t.Fatalf("expected 0 top-level completion pushes for child subagent, got %d", sender.count.Load())
		}
	})
}

func TestWatcherSwarmCollaborationSuppressesIntermediateCompletion(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-time watcher swarm quiescence test in short mode")
	}
	home := testutil.TempHome(t)

	coordID := "cas-swarm-coord-59"
	workerID := "cas-swarm-worker-59"
	monitorID := "cas-swarm-monitor-59"
	swarmDir := filepath.Join(home, ".gemini", "antigravity", "brain", coordID, ".system_generated", "swarm")
	if err := os.MkdirAll(swarmDir, 0755); err != nil {
		t.Fatal(err)
	}

	writeMembers := func(killed bool) {
		k := "false"
		if killed {
			k = "true"
		}
		data := `{
			"title": "Issue 59 Swarm",
			"members": {
				"coordinator": {"conversation_id": "` + coordID + `", "role": "coordinator", "wake_mode": "mentions", "last_read_seq": 2, "killed": false},
				"worker-e2e": {"conversation_id": "` + workerID + `", "role": "worker", "wake_mode": "mentions", "last_read_seq": 2, "killed": ` + k + `},
				"monitor": {"conversation_id": "` + monitorID + `", "role": "monitor", "wake_mode": "mentions", "last_read_seq": 2, "killed": ` + k + `}
			}
		}`
		if err := os.WriteFile(filepath.Join(swarmDir, "members.json"), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	writeMembers(false)

	var mu sync.Mutex
	curNow := time.Date(2026, 12, 4, 23, 30, 0, 0, time.UTC)
	coordStatus := "CASCADE_RUN_STATUS_RUNNING"
	coordSteps := 10
	workerStatus := "CASCADE_RUN_STATUS_IDLE"
	workerNotFullyIdle := true
	workerBgCount := 1
	monitorStatus := "CASCADE_RUN_STATUS_IDLE"
	monitorNotFullyIdle := true
	listBgTaskActive := false

	mockUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		cSt := coordStatus
		cSteps := coordSteps
		wSt := workerStatus
		wNFI := workerNotFullyIdle
		wBg := workerBgCount
		mSt := monitorStatus
		mNFI := monitorNotFullyIdle
		bgActive := listBgTaskActive
		ts := curNow.Format(time.RFC3339)
		mu.Unlock()

		if strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories") {
			resp := map[string]interface{}{
				"trajectorySummaries": map[string]interface{}{
					coordID: map[string]interface{}{
						"summary":          "Swarm coordinator session",
						"status":           cSt,
						"stepCount":        cSteps,
						"lastModifiedTime": ts,
					},
					workerID: map[string]interface{}{
						"summary":             "E2E worker",
						"status":              wSt,
						"stepCount":           25,
						"notFullyIdle":        wNFI,
						"backgroundTaskCount": wBg,
						"lastModifiedTime":    ts,
						"trajectoryMetadata": map[string]interface{}{
							"parentConversationId": coordID,
							"nestingDepth":         1,
						},
					},
					monitorID: map[string]interface{}{
						"summary":          "Swarm monitor",
						"status":           mSt,
						"stepCount":        8,
						"notFullyIdle":     mNFI,
						"lastModifiedTime": ts,
						"trajectoryMetadata": map[string]interface{}{
							"parentConversationId": coordID,
							"nestingDepth":         1,
						},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}

		if strings.HasSuffix(r.URL.Path, "/ListBackgroundTasks") {
			tasks := []map[string]interface{}{}
			if bgActive {
				tasks = append(tasks, map[string]interface{}{
					"conversationId": workerID,
					"task": map[string]interface{}{
						"taskId":      "task-e2e-1",
						"toolName":    "run_command",
						"toolSummary": "Running E2E tests",
						"isDaemon":    false,
					},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"tasks": tasks})
			return
		}

		if strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"status": cSt,
				"trajectory": map[string]interface{}{
					"trajectoryId": coordID,
					"cascadeId":    coordID,
					"steps": []map[string]interface{}{
						{"type": "CORTEX_STEP_TYPE_USER_INPUT", "status": "CORTEX_STEP_STATUS_DONE"},
						{
							"type":            "CORTEX_STEP_TYPE_PLANNER_RESPONSE",
							"status":          "CORTEX_STEP_STATUS_DONE",
							"plannerResponse": map[string]interface{}{"response": "已同步当前进度给各 worker。"},
						},
					},
				},
			})
			return
		}

		http.NotFound(w, r)
	}))
	defer mockUpstream.Close()

	port := mockUpstream.Listener.Addr().(*net.TCPAddr).Port
	sender := &mockSender{}
	p := proxy.NewProxy(inspector.NewInspector(10 * time.Second))
	p.SetTestUpstream(port, "test-token")

	notif := NewNotifierWithSender(config.NotificationConfig{Enabled: true}, sender)
	watcher := NewWatcher(p, notif)
	watcher.swarmIdleGrace = 8 * time.Second
	watcher.nowFunc = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curNow
	}

	// 1. Baseline sync with coordinator RUNNING
	watcher.scanOnce()

	// 2. Coordinator replies to monitor nudge and returns to IDLE while worker-e2e is IDLE (waiting) with notFullyIdle=true.
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	coordStatus = "CASCADE_RUN_STATUS_IDLE"
	coordSteps = 14
	curNow = curNow.Add(2 * time.Second)
	mu.Unlock()

	if running := watcher.scanOnce(); running == 0 {
		t.Fatalf("expected runningCount > 0 while waiting worker holds notFullyIdle=true")
	}
	if sender.count.Load() != 0 {
		t.Fatalf("expected 0 false completion pushes while Swarm worker is waiting on background work, got %d", sender.count.Load())
	}

	// 3. Coordinator wakes up again, then returns to IDLE; upstream omits notFullyIdle/backgroundTaskCount on worker,
	// but ListBackgroundTasks reports worker's non-daemon E2E command.
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	coordStatus = "CASCADE_RUN_STATUS_RUNNING"
	coordSteps = 18
	workerNotFullyIdle = false
	workerBgCount = 0
	monitorNotFullyIdle = false
	listBgTaskActive = true
	curNow = curNow.Add(5 * time.Second)
	mu.Unlock()
	watcher.scanOnce()

	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	coordStatus = "CASCADE_RUN_STATUS_IDLE"
	coordSteps = 20
	curNow = curNow.Add(2 * time.Second)
	mu.Unlock()
	if running := watcher.scanOnce(); running == 0 {
		t.Fatalf("expected runningCount > 0 when ListBackgroundTasks reports active non-daemon worker task")
	}
	if sender.count.Load() != 0 {
		t.Fatalf("expected 0 false completion pushes when ListBackgroundTasks reports active worker task, got %d", sender.count.Load())
	}

	// 4. Worker's background command finishes and briefly enters a 3-second handoff gap before worker wakes up.
	// Swarm quiescence grace window (8s) must hold NotifyCompleted.
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	listBgTaskActive = false
	curNow = curNow.Add(3 * time.Second)
	mu.Unlock()
	if running := watcher.scanOnce(); running == 0 {
		t.Fatalf("expected runningCount > 0 during Swarm quiescence handoff grace window")
	}
	if sender.count.Load() != 0 {
		t.Fatalf("expected 0 false completion pushes during 3s handoff gap, got %d", sender.count.Load())
	}

	// 5. Worker wakes up, finishes, coordinator kills workers and delivers final response -> immediate completion push!
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	workerStatus = "CASCADE_RUN_STATUS_RUNNING"
	curNow = curNow.Add(2 * time.Second)
	mu.Unlock()
	watcher.scanOnce()

	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	workerStatus = "CASCADE_RUN_STATUS_IDLE"
	coordStatus = "CASCADE_RUN_STATUS_RUNNING"
	coordSteps = 26
	curNow = curNow.Add(3 * time.Second)
	mu.Unlock()
	watcher.scanOnce()

	writeMembers(true)
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	coordStatus = "CASCADE_RUN_STATUS_IDLE"
	coordSteps = 30
	curNow = curNow.Add(2 * time.Second)
	mu.Unlock()
	if running := watcher.scanOnce(); running != 0 {
		t.Fatalf("expected runningCount == 0 once all Swarm workers are killed and coordinator finishes, got %d", running)
	}
	if sender.count.Load() != 1 {
		t.Fatalf("expected exactly 1 completion push when Swarm genuinely completes, got %d", sender.count.Load())
	}

	// 6. Subsequent idle scan must not duplicate.
	watcher.scanOnce()
	if sender.count.Load() != 1 {
		t.Fatalf("expected still 1 completion push on subsequent idle scan, got %d", sender.count.Load())
	}
}

func TestWatcherSwarmUnkilledWorkersNotifyAfterQuiescenceGrace(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-time watcher swarm quiescence grace test in short mode")
	}
	home := testutil.TempHome(t)

	coordID := "cas-swarm-grace-59"
	workerID := "cas-swarm-grace-worker-59"
	swarmDir := filepath.Join(home, ".gemini", "antigravity", "brain", coordID, ".system_generated", "swarm")
	if err := os.MkdirAll(swarmDir, 0755); err != nil {
		t.Fatal(err)
	}
	membersJSON := `{
		"title": "Unkilled Swarm",
		"members": {
			"coordinator": {"conversation_id": "` + coordID + `", "role": "coordinator", "wake_mode": "mentions", "last_read_seq": 1, "killed": false},
			"worker-1": {"conversation_id": "` + workerID + `", "role": "worker", "wake_mode": "mentions", "last_read_seq": 1, "killed": false}
		}
	}`
	if err := os.WriteFile(filepath.Join(swarmDir, "members.json"), []byte(membersJSON), 0644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	curNow := time.Date(2026, 12, 4, 23, 40, 0, 0, time.UTC)
	workerMod := curNow
	coordStatus := "CASCADE_RUN_STATUS_RUNNING"
	coordSteps := 10

	mockUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		cSt := coordStatus
		cSteps := coordSteps
		cTs := curNow.Format(time.RFC3339)
		wTs := workerMod.Format(time.RFC3339)
		mu.Unlock()

		if strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories") {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"trajectorySummaries": map[string]interface{}{
					coordID: map[string]interface{}{
						"summary":          "Swarm grace test",
						"status":           cSt,
						"stepCount":        cSteps,
						"lastModifiedTime": cTs,
					},
					workerID: map[string]interface{}{
						"summary":          "Idle worker",
						"status":           "CASCADE_RUN_STATUS_IDLE",
						"stepCount":        12,
						"lastModifiedTime": wTs,
						"trajectoryMetadata": map[string]interface{}{
							"parentConversationId": coordID,
							"nestingDepth":         1,
						},
					},
				},
			})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"status": cSt,
				"trajectory": map[string]interface{}{
					"trajectoryId": coordID,
					"cascadeId":    coordID,
					"steps": []map[string]interface{}{
						{"type": "CORTEX_STEP_TYPE_USER_INPUT", "status": "CORTEX_STEP_STATUS_DONE"},
						{
							"type":            "CORTEX_STEP_TYPE_PLANNER_RESPONSE",
							"status":          "CORTEX_STEP_STATUS_DONE",
							"plannerResponse": map[string]interface{}{"response": "任务已完成，结果已汇总。"},
						},
					},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer mockUpstream.Close()

	port := mockUpstream.Listener.Addr().(*net.TCPAddr).Port
	sender := &mockSender{}
	p := proxy.NewProxy(inspector.NewInspector(10 * time.Second))
	p.SetTestUpstream(port, "test-token")

	notif := NewNotifierWithSender(config.NotificationConfig{Enabled: true}, sender)
	watcher := NewWatcher(p, notif)
	watcher.swarmIdleGrace = 8 * time.Second
	watcher.nowFunc = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curNow
	}

	// Baseline sync (RUNNING)
	watcher.scanOnce()

	// Coordinator drops to IDLE while unkilled worker was active just now -> enters 8s quiescence grace.
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	coordStatus = "CASCADE_RUN_STATUS_IDLE"
	coordSteps = 12
	curNow = curNow.Add(1 * time.Second)
	mu.Unlock()
	if running := watcher.scanOnce(); running == 0 {
		t.Fatalf("expected runningCount > 0 at start of Swarm quiescence grace")
	}
	if sender.count.Load() != 0 {
		t.Fatalf("expected 0 pushes at start of Swarm quiescence grace, got %d", sender.count.Load())
	}

	// 4 seconds later: still within 8s grace -> still 0 pushes.
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	curNow = curNow.Add(4 * time.Second)
	mu.Unlock()
	watcher.scanOnce()
	if sender.count.Load() != 0 {
		t.Fatalf("expected 0 pushes at 4s inside 8s grace, got %d", sender.count.Load())
	}

	// 5 more seconds later (total 9s >= 8s grace) with no worker activity -> exactly 1 push!
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	curNow = curNow.Add(5 * time.Second)
	mu.Unlock()
	if running := watcher.scanOnce(); running != 0 {
		t.Fatalf("expected runningCount == 0 after Swarm quiescence grace elapsed, got %d", running)
	}
	if sender.count.Load() != 1 {
		t.Fatalf("expected 1 push after Swarm quiescence grace elapsed, got %d", sender.count.Load())
	}
}

func TestWatcherSteadyStateDetailFetchThrottling(t *testing.T) {
	var mu sync.Mutex
	curStatus := "CASCADE_RUN_STATUS_RUNNING"
	curSteps := 10
	curNow := time.Date(2026, 12, 7, 14, 0, 0, 0, time.UTC)
	detailFetches := 0
	getFetches := func() int {
		mu.Lock()
		defer mu.Unlock()
		return detailFetches
	}

	mockUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		st := curStatus
		steps := curSteps
		mu.Unlock()

		if strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories") {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"trajectorySummaries": map[string]interface{}{
					"cas_throttle_1": map[string]interface{}{
						"summary":          "Steady throttle test",
						"status":           st,
						"stepCount":        steps,
						"lastModifiedTime": "2026-12-07T06:00:00Z",
					},
				},
			})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
			mu.Lock()
			detailFetches++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"status": st,
				"trajectory": map[string]interface{}{
					"trajectoryId": "cas_throttle_1",
					"cascadeId":    "cas_throttle_1",
					"steps": []map[string]interface{}{
						{"type": "CORTEX_STEP_TYPE_USER_INPUT", "status": "CORTEX_STEP_STATUS_DONE"},
					},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer mockUpstream.Close()

	port := mockUpstream.Listener.Addr().(*net.TCPAddr).Port
	sender := &mockSender{}
	p := proxy.NewProxy(inspector.NewInspector(10 * time.Second))
	p.SetTestUpstream(port, "test-token")

	notif := NewNotifierWithSender(config.NotificationConfig{Enabled: true}, sender)
	watcher := NewWatcher(p, notif)
	watcher.steadyDetailInterval = 3 * time.Second
	watcher.steadyDetailCacheMaxAge = 100 * time.Millisecond
	watcher.nowFunc = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curNow
	}

	// 1. Baseline sync records running session without fetching details yet.
	watcher.scanOnceWithMaxAge(15 * time.Second)
	if got := getFetches(); got != 0 {
		t.Fatalf("expected 0 detail fetches on baseline sync, got %d", got)
	}

	// 2. First active scan fetches details because lastDetailFetchAt is zero.
	mu.Lock()
	curNow = curNow.Add(500 * time.Millisecond)
	mu.Unlock()
	if running := watcher.scanOnceWithMaxAge(15 * time.Second); running != 1 {
		t.Fatalf("expected runningCount=1, got %d", running)
	}
	if got := getFetches(); got != 1 {
		t.Fatalf("expected 1 detail fetch on first active scan, got %d", got)
	}

	// 3. Repeated steady-state reactive scans within 3s must skip redundant GetCascadeTrajectory calls
	//    while preserving runningCount == 1.
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	curNow = curNow.Add(1 * time.Second)
	mu.Unlock()
	if running := watcher.scanOnceWithMaxAge(15 * time.Second); running != 1 {
		t.Fatalf("expected runningCount=1 during throttled steady scan, got %d", running)
	}
	if got := getFetches(); got != 1 {
		t.Fatalf("expected steady-state scan within 3s to skip detail fetch, got %d", got)
	}

	// 4. Step count change triggers immediate detail fetch even within 3s.
	mu.Lock()
	curSteps = 11
	curNow = curNow.Add(500 * time.Millisecond)
	mu.Unlock()
	if running := watcher.scanOnceWithMaxAge(1 * time.Millisecond); running != 1 {
		t.Fatalf("expected runningCount=1 on step advance, got %d", running)
	}
	if got := getFetches(); got != 2 {
		t.Fatalf("expected immediate detail fetch when stepCount advances, got %d", got)
	}

	// 5. After steadyDetailInterval (3s) elapses and trajCache ages past steadyDetailCacheMaxAge,
	//    keepalive scan refreshes details again.
	time.Sleep(150 * time.Millisecond)
	mu.Lock()
	curNow = curNow.Add(4 * time.Second)
	mu.Unlock()
	if running := watcher.scanOnceWithMaxAge(15 * time.Second); running != 1 {
		t.Fatalf("expected runningCount=1 on keepalive refresh, got %d", running)
	}
	if got := getFetches(); got != 3 {
		t.Fatalf("expected keepalive detail fetch after 3s elapsed, got %d", got)
	}
}

func TestWatcherSleepGuardReleasesOnStalledOrApprovalWaitingSession(t *testing.T) {
	now := time.Date(2026, 12, 9, 3, 10, 0, 0, time.UTC)
	w := &Watcher{
		knownSessions: map[string]*sessionTrackingState{
			"sess-running": {
				lastStatus:     "CASCADE_RUN_STATUS_RUNNING",
				lastProgressAt: now,
				lastUpdated:    now,
			},
		},
		sleepGuardStallTimeout: 45 * time.Minute,
	}

	if !w.hasActiveSleepGuardSession(now.Add(10 * time.Minute)) {
		t.Fatal("expected active sleep guard while session made recent progress")
	}
	if w.hasActiveSleepGuardSession(now.Add(46 * time.Minute)) {
		t.Fatal("expected sleep guard to release after 45m without progress")
	}

	// Unattended approval wait >10m must also release sleep guard even if status is RUNNING.
	w.knownSessions["sess-running"].lastProgressAt = now.Add(20 * time.Minute)
	w.knownSessions["sess-running"].pendingApprovalKey = "approval-1"
	w.knownSessions["sess-running"].pendingApprovalSince = now
	if w.hasActiveSleepGuardSession(now.Add(15 * time.Minute)) {
		t.Fatal("expected sleep guard to release when session waits unattended on approval >10m")
	}

	// Background task waiting within 45m stays active, past 45m releases.
	w.knownSessions = map[string]*sessionTrackingState{
		"sess-bg": {
			lastStatus:           "CASCADE_RUN_STATUS_IDLE",
			waitingForBackground: true,
			waitingBgSince:       now,
			lastUpdated:          now.Add(50 * time.Minute),
		},
	}
	if !w.hasActiveSleepGuardSession(now.Add(30 * time.Minute)) {
		t.Fatal("expected active sleep guard during 30m background task")
	}
	if w.hasActiveSleepGuardSession(now.Add(46 * time.Minute)) {
		t.Fatal("expected sleep guard to release after 45m stalled background wait")
	}

	// Swarm parent idle >45m while worker keeps advancing lastModifiedTime -> must stay active.
	w.knownSessions = map[string]*sessionTrackingState{
		"sess-swarm": {
			lastStatus:           "CASCADE_RUN_STATUS_IDLE",
			waitingForBackground: true,
			waitingBgSince:       now,
			swarmLastModNano:     now.Add(50 * time.Minute).UnixNano(),
			lastUpdated:          now.Add(55 * time.Minute),
		},
	}
	if !w.hasActiveSleepGuardSession(now.Add(55 * time.Minute)) {
		t.Fatal("expected sleep guard to stay active while swarm worker advances lastModifiedTime")
	}
	// Once both parent and worker stop advancing past 45m -> must release.
	if w.hasActiveSleepGuardSession(now.Add(96 * time.Minute)) {
		t.Fatal("expected sleep guard to release after both parent and swarm worker stall past 45m")
	}
}

func TestWatcherSnapshotArchivedIDsAndNilFallback(t *testing.T) {
	home := testutil.TempHome(t)
	annDir := filepath.Join(home, ".gemini", "antigravity", "annotations")
	if err := os.MkdirAll(annDir, 0755); err != nil {
		t.Fatalf("mkdir annotations: %v", err)
	}
	diskArchivedID := "cas_disk_archived_1"
	if err := os.WriteFile(filepath.Join(annDir, diskArchivedID+".pbtxt"), []byte("archived: true\n"), 0644); err != nil {
		t.Fatalf("write annotation: %v", err)
	}

	// 1. When ArchivedIDs map is non-nil, watcher trusts it directly without falling back.
	precomputed := map[string]bool{
		"cas_precomputed_archived": true,
	}
	if !isSnapshotSummaryArchived(precomputed, "cas_precomputed_archived", false) {
		t.Fatalf("expected precomputed ArchivedIDs entry to return true")
	}
	if isSnapshotSummaryArchived(precomputed, diskArchivedID, false) {
		t.Fatalf("expected non-nil ArchivedIDs map to take precedence without secondary disk lookup")
	}

	// 2. When ArchivedIDs map is nil, watcher safely falls back to proxy.IsCascadeArchivedFlag.
	if !isSnapshotSummaryArchived(nil, "cas_summary_archived", true) {
		t.Fatalf("expected nil ArchivedIDs fallback to honor summaryArchived=true")
	}
	if !isSnapshotSummaryArchived(nil, diskArchivedID, false) {
		t.Fatalf("expected nil ArchivedIDs fallback to honor disk annotation archived=true")
	}
	if isSnapshotSummaryArchived(nil, "cas_active_1", false) {
		t.Fatalf("expected non-archived cascade to return false on nil fallback")
	}

	// 3. End-to-end: FetchWatcherLightweightSnapshot populates ArchivedIDs and Watcher skips archived sessions.
	mockUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories") {
			_, _ = w.Write([]byte(`{
				"trajectorySummaries": {
					"` + diskArchivedID + `": {
						"summary": "Archived via disk annotation",
						"status": "CASCADE_RUN_STATUS_RUNNING",
						"stepCount": 5,
						"lastModifiedTime": "2026-12-13T00:00:00Z"
					},
					"cas_live_running": {
						"summary": "Active running session",
						"status": "CASCADE_RUN_STATUS_RUNNING",
						"stepCount": 3,
						"lastModifiedTime": "2026-12-13T00:00:00Z"
					}
				}
			}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
			_, _ = w.Write([]byte(`{"status":"CASCADE_RUN_STATUS_RUNNING","trajectory":{"steps":[]}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer mockUpstream.Close()

	port := mockUpstream.Listener.Addr().(*net.TCPAddr).Port
	p := proxy.NewProxy(inspector.NewInspector(10 * time.Second))
	p.SetTestUpstream(port, "test-token")

	snap, err := p.FetchWatcherLightweightSnapshot(0, time.Now())
	if err != nil {
		t.Fatalf("FetchWatcherLightweightSnapshot failed: %v", err)
	}
	if snap.ArchivedIDs == nil || !snap.ArchivedIDs[diskArchivedID] {
		t.Fatalf("expected snap.ArchivedIDs[%q]=true, got %+v", diskArchivedID, snap.ArchivedIDs)
	}
	if snap.ArchivedIDs["cas_live_running"] {
		t.Fatalf("expected cas_live_running not archived, got %+v", snap.ArchivedIDs)
	}

	sender := &mockSender{}
	notif := NewNotifierWithSender(config.NotificationConfig{Enabled: true}, sender)
	w := NewWatcher(p, notif)
	// Initial sync + regular scan: only cas_live_running should be tracked/counted as running.
	_ = w.scanOnce()
	running := w.scanOnce()
	if running != 1 {
		t.Fatalf("expected running=1 (archived session skipped), got %d", running)
	}
	w.mu.RLock()
	_, trackedArchived := w.knownSessions[diskArchivedID]
	_, trackedLive := w.knownSessions["cas_live_running"]
	w.mu.RUnlock()
	if trackedArchived {
		t.Fatalf("expected archived session %q not tracked in knownSessions", diskArchivedID)
	}
	if !trackedLive {
		t.Fatalf("expected live session cas_live_running tracked in knownSessions")
	}
}

func TestWatcherArchivedSessionFromSnapshotClearsKnownSession(t *testing.T) {
	tmpHome := testutil.TempHome(t)
	for _, k := range []string{
		"ANTIGRAVITY_APP_DATA_DIR",
		"MGY_ANTIGRAVITY_DATA_DIR",
		"MULTIGRAVITY_ANTIGRAVITY_DATA_DIR",
		"MGY_PREFER_TARGET",
		"MULTIGRAVITY_PREFER_TARGET",
		"MGY_STRICT_DATA_DIR",
		"MULTIGRAVITY_STRICT_DATA_DIR",
		"MGY_PROFILE",
		"MULTIGRAVITY_PROFILE",
	} {
		t.Setenv(k, "")
	}
	desktopRoot := filepath.Join(tmpHome, ".gemini", "antigravity")
	annDir := filepath.Join(desktopRoot, "annotations")
	convDir := filepath.Join(desktopRoot, "conversations")
	if err := os.MkdirAll(annDir, 0o700); err != nil {
		t.Fatalf("mkdir annotations: %v", err)
	}
	if err := os.MkdirAll(convDir, 0o700); err != nil {
		t.Fatalf("mkdir conversations: %v", err)
	}

	const cid = "55555555-5555-4555-8555-555555555555"
	if err := os.WriteFile(filepath.Join(convDir, cid+".db"), []byte("db"), 0o600); err != nil {
		t.Fatalf("write conv db: %v", err)
	}

	var mu sync.Mutex
	archivedInSummary := false
	statusVal := "CASCADE_RUN_STATUS_RUNNING"

	mockUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		isArch := archivedInSummary
		st := statusVal
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories") {
			annJSON := `{}`
			if isArch {
				annJSON = `{"archived": true}`
			}
			_, _ = w.Write([]byte(`{
				"trajectorySummaries": {
					"` + cid + `": {
						"summary": "Session to archive",
						"status": "` + st + `",
						"stepCount": 5,
						"annotations": ` + annJSON + `,
						"lastModifiedTime": "2026-12-13T10:00:00Z"
					}
				}
			}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
			_, _ = w.Write([]byte(`{
				"status": "` + st + `",
				"trajectory": {
					"trajectoryId": "` + cid + `",
					"cascadeId": "` + cid + `",
					"steps": [
						{"type": "CORTEX_STEP_TYPE_USER_INPUT", "status": "CORTEX_STEP_STATUS_DONE"}
					]
				}
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer mockUpstream.Close()

	var laMu sync.Mutex
	var laRequests []APNsLiveActivityRequest
	apnsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req APNsLiveActivityRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		laMu.Lock()
		laRequests = append(laRequests, req)
		laMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer apnsSrv.Close()

	store, err := NewPushDeviceStore(filepath.Join(tmpHome, "push_devices.json"))
	if err != nil {
		t.Fatalf("NewPushDeviceStore: %v", err)
	}
	if err := store.UpsertLiveActivityToken("dev-arch-1", "ios", cid, strings.Repeat("aa", 32), "production"); err != nil {
		t.Fatalf("UpsertLiveActivityToken: %v", err)
	}

	port := mockUpstream.Listener.Addr().(*net.TCPAddr).Port
	sender := &mockSender{}
	p := proxy.NewProxy(inspector.NewInspector(time.Hour))
	defer p.Shutdown()
	p.SetTestUpstream(port, "test-token")

	notif := NewNotifierWithSender(config.NotificationConfig{
		Enabled:                 true,
		APNSEnabled:             true,
		APNSRelayURL:            apnsSrv.URL,
		LiveActivityPushEnabled: true,
	}, sender)
	notif.AttachPushStore(store)
	notif.AttachAPNsClient(NewAPNsRelayClient(apnsSrv.URL, store), true)
	watcher := NewWatcher(p, notif)

	// Baseline sync tracks running session; seed a pending approval key to verify archive cleanup.
	watcher.scanOnce()
	watcher.mu.Lock()
	stEntry, tracked := watcher.knownSessions[cid]
	if tracked {
		stEntry.pendingApprovalKey = "pi:5:run_command"
	}
	watcher.mu.Unlock()
	if !tracked {
		t.Fatalf("expected running session %s to be tracked in knownSessions", cid)
	}
	if !notif.LiveActivity().HasStateForCascade(cid) {
		t.Fatalf("expected Live Activity state for %s before archiving", cid)
	}

	// Session is archived -> Watcher uses snap.ArchivedIDs to evict from knownSessions,
	// dismiss the pending approval, and immediately end the Live Activity without a completion alert.
	mu.Lock()
	archivedInSummary = true
	statusVal = "CASCADE_RUN_STATUS_IDLE"
	mu.Unlock()

	if running := watcher.scanOnce(); running != 0 {
		t.Fatalf("expected 0 running tasks after session archived, got %d", running)
	}
	watcher.mu.RLock()
	_, stillTracked := watcher.knownSessions[cid]
	watcher.mu.RUnlock()
	if stillTracked {
		t.Fatalf("expected archived session %s to be removed from knownSessions", cid)
	}

	sender.mu.Lock()
	payloads := append([]PushPayload(nil), sender.payloads...)
	sender.mu.Unlock()
	if len(payloads) != 1 || payloads[0].Action != "dismiss_approval" || payloads[0].CascadeID != cid {
		t.Fatalf("expected exactly 1 dismiss_approval push for %s, got %+v", cid, payloads)
	}

	laMu.Lock()
	laCopy := append([]APNsLiveActivityRequest(nil), laRequests...)
	laMu.Unlock()
	if len(laCopy) != 1 || laCopy[0].Event != "end" {
		t.Fatalf("expected Live Activity end event on archive, got %+v", laCopy)
	}
	if notif.LiveActivity().HasStateForCascade(cid) {
		t.Fatalf("expected Live Activity state for %s to be cleared after archiving", cid)
	}
}
