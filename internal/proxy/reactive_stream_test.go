package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStreamSummariesPartialBurstPreservesDraftAndQueue(t *testing.T) {
	for _, backend := range []string{backendTypeLocal, backendTypeRemoteAICode} {
		t.Run(backend, func(t *testing.T) {
			p, _ := setupIsolatedDraftEnv(t)
			resetQueueCoordForTest(t)
			const cid = "burst-201"
			t.Cleanup(func() { ClearExternallyEvictedCascade("burst-250") })
			put := doDraftPut(t, p, map[string]any{"scopeKey": "conv:" + cid, "deviceId": "ios", "text": "unsent"})
			if put.Code != http.StatusOK {
				t.Fatal(put.Body.String())
			}
			p.queueStopCh = make(chan struct{})
			defer p.stopManagedQueueWatcher()
			queued := p.EnqueueManagedQueueItem(cid, "msg", "", map[string]any{"text": "queued"})
			chunk := func(start, end int) []byte {
				updates := make(map[string]any)
				for i := start; i <= end; i++ {
					id := fmt.Sprintf("burst-%03d", i)
					updates[id] = map[string]any{"summary": id, "stepCount": 1}
				}
				body, _ := json.Marshal(map[string]any{"updates": updates})
				return encodeConnectEnvelope(body)
			}
			first, second, tail := chunk(1, 100), chunk(101, 200), chunk(201, 250)
			stage := make(chan string, 1)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/connect+json")
				phase := <-stage
				if phase == "explicit" {
					_, _ = w.Write(encodeConnectEnvelope([]byte(`{"removedIds":["burst-250"]}`)))
					return
				}
				_, _ = w.Write(first)
				switch phase {
				case "EOF":
					w.(http.Flusher).Flush()
					panic(http.ErrAbortHandler)
				case "idle":
					w.(http.Flusher).Flush()
					time.Sleep(200 * time.Millisecond)
					_, _ = w.Write(chunk(101, 101))
				case "complete":
					_, _ = w.Write(second)
					_, _ = w.Write(tail)
				case "delete":
					_, _ = w.Write(second)
					_, _ = w.Write(chunk(202, 250))
				}
			}))
			defer srv.Close()
			port := srv.Listener.Addr().(*net.TCPAddr).Port
			p.streamClient = srv.Client()
			h := &p.summariesHub
			h.port = port
			h.ready = true
			previous := make(map[string]json.RawMessage, 250)
			for i := 1; i <= 250; i++ {
				previous[fmt.Sprintf("burst-%03d", i)] = json.RawMessage(`{"summary":"old"}`)
			}
			p.applyReactiveSummaryUpdatesForBackend(port, "tok", backend, previous, true)
			for _, step := range []struct {
				name  string
				count int
			}{{"EOF", 250}, {"idle", 250}, {"explicit", 249}, {"complete", 250}, {"delete", 249}} {
				stage <- step.name
				var frames int
				if backend == backendTypeLocal {
					frames, _ = h.streamSummariesOnce(context.Background(), p, port, "tok", 0)
				} else {
					frames, _ = h.streamRemoteSummariesOnce(context.Background(), p, port, "tok", 0, backend)
				}
				snap, _ := h.SnapshotEntries(port)
				if frames == 0 || len(snap) != step.count || len(p.allTrajectories.entries) != step.count {
					t.Fatalf("%s: frames=%d hub=%d trajectories=%d", step.name, frames, len(snap), len(p.allTrajectories.entries))
				}
				switch step.name {
				case "EOF":
					if string(snap["burst-001"]) != `{"summary":"old"}` {
						t.Fatal("EOF committed an incomplete burst")
					}
				case "idle":
					if !strings.Contains(string(snap["burst-001"]), "burst-001") || !strings.Contains(string(snap["burst-101"]), "burst-101") {
						t.Fatal("missing idle batch or subsequent delta")
					}
				case "explicit":
					if snap["burst-250"] != nil {
						t.Fatal("explicit delete was ignored")
					}
				}
				draftsMu.Lock()
				draft := cloneDraft(draftsStore["conv:"+cid])
				draftsMu.Unlock()
				items := p.GetManagedQueuedMessages(cid)
				if step.name == "delete" {
					if snap[cid] != nil || !draft.Deleted || len(items) != 0 {
						t.Fatal("complete snapshot omission did not purge draft and queue")
					}
				} else if snap[cid] == nil || draft.Deleted || draft.Text != "unsent" || len(items) != 1 || items[0].ID != queued.ID {
					t.Fatalf("%s: lost session, draft or queue", step.name)
				}
			}
		})
	}
}

func TestReactiveStreamsClearLiveDuringBackoff(t *testing.T) {
	const cid = "reactive-backoff"
	disconnect := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/connect+json")
		_, _ = w.Write(encodeConnectEnvelope([]byte(`{"update":{"status":"running"},"updates":{}}`)))
		w.(http.Flusher).Flush()
		select {
		case <-disconnect:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	p := &Proxy{activePort: port, streamClient: srv.Client()}
	p.summariesHub.port = port
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		p.summariesHub.run(ctx, p, port, 0)
	}()
	defer wg.Wait()
	defer cancel()
	defer p.agentStateHub.StopAll()
	defer p.agentStateHub.Acquire(p, cid)()
	waitForLive := func(live bool, status string) {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if p.summariesHub.IsLive() == live && p.agentStateHub.IsLive(cid) == live && p.agentStateHub.LiveStatus(cid) == status {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("expected both streams live=%v, status=%q", live, status)
	}
	waitForLive(true, "running")
	close(disconnect)
	waitForLive(false, "")
}

func TestStreamSummariesOnce_NoStagingMapRaceAfterCommit(t *testing.T) {
	const entryCount = 500
	updates := make(map[string]interface{}, entryCount)
	ids := make([]string, entryCount)
	for i := 0; i < entryCount; i++ {
		id := fmt.Sprintf("33333333-3333-4444-8555-%012d", i)
		ids[i] = id
		updates[id] = map[string]interface{}{
			"summary":          fmt.Sprintf("Task %d", i),
			"stepCount":        1,
			"status":           "CASCADE_RUN_STATUS_IDLE",
			"lastModifiedTime": "2026-12-12T01:00:00Z",
		}
	}
	framePayload, err := json.Marshal(map[string]interface{}{
		"updates": updates,
	})
	if err != nil {
		t.Fatalf("marshal frame: %v", err)
	}
	frame := append(encodeConnectEnvelope(framePayload), encodeConnectEnvelope([]byte(`{"updates":{}}`))...)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/JetboxSubscribeToSummaries") {
			w.Header().Set("Content-Type", "application/connect+json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(frame)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	_, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split host port: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parse port: %v", err)
	}

	p := &Proxy{
		mediumClient: srv.Client(),
		streamClient: srv.Client(),
		activePort:   port,
		activeToken:  "tok",
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(offset int) {
			defer wg.Done()
			i := offset
			for {
				select {
				case <-stop:
					return
				default:
					p.summariesHub.deleteEntryReported(ids[i%entryCount])
					i++
				}
			}
		}(w * 17)
	}

	for gen := uint64(1); gen <= 15; gen++ {
		p.summariesHub.mu.Lock()
		p.summariesHub.port = port
		p.summariesHub.runGen = gen
		p.summariesHub.mu.Unlock()

		frames, supported := p.summariesHub.streamSummariesOnce(context.Background(), p, port, "tok", gen)
		if !supported || frames == 0 {
			t.Fatalf("gen %d: expected frames > 0 and supported=true, got frames=%d supported=%v", gen, frames, supported)
		}
	}

	close(stop)
	wg.Wait()
}
