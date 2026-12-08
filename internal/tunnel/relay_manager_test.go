package tunnel

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"antigravity-mobile/internal/config"
	"antigravity-mobile/internal/relay"
)

type fakeProvider struct {
	publicURL string
	subdomain string
	started   atomic.Int32
	stopped   atomic.Int32
	onConn    func(relay.NodeConfig)
}

func (f *fakeProvider) Start(ctx context.Context) error {
	f.started.Add(1)
	if f.onConn != nil {
		go f.onConn(relay.NodeConfig{URL: f.publicURL, Subdomain: f.subdomain, ID: "fake"})
	}
	return nil
}

func (f *fakeProvider) Stop()             { f.stopped.Add(1) }
func (f *fakeProvider) PublicURL() string { return f.publicURL }
func (f *fakeProvider) Subdomain() string { return f.subdomain }
func (f *fakeProvider) Mode() string      { return ModeRelayV1 }

type fakeOfficialRunner struct {
	stopped atomic.Int32
}

func (f *fakeOfficialRunner) Stop() { f.stopped.Add(1) }

func makeTestRelayToken(domain string) string {
	payload, _ := json.Marshal(map[string]any{
		"v":   1,
		"sid": "deadbeef",
		"dom": domain,
	})
	return "mgyr1." + base64.RawURLEncoding.EncodeToString(payload) + ".fakesig"
}

func TestRelayManager_SeedFromEnvAndConcurrentOfficialToggle(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "relays.json")

	var mu sync.Mutex
	customProviders := map[string]*fakeProvider{}
	var officialRunners []*fakeOfficialRunner
	var lastHosts []string

	mgr, err := NewRelayManager(RelayManagerOptions{
		StorePath:      storePath,
		AllowTunnels:   true,
		StopGraceDelay: 10 * time.Millisecond,
		CFConfig:       config.CloudflareConfig{Enabled: true, WorkerURL: "https://dispatcher.multigravity.app"},
		EnvCustomRelay: config.CustomRelayConfig{
			Endpoint:  "wss://ctl.example.test/_mgy_tunnel",
			Token:     makeTestRelayToken("frp.example.test"),
			PublicURL: "https://frp.example.test",
		},
		OnRelayHostsChanged: func(urls []string) {
			mu.Lock()
			lastHosts = append([]string(nil), urls...)
			mu.Unlock()
		},
		CustomProviderFactory: func(ctx context.Context, res *CFTunnelResult, opts ProviderOptions) (Provider, error) {
			fp := &fakeProvider{publicURL: res.URL, subdomain: res.Subdomain, onConn: opts.OnConnected}
			mu.Lock()
			customProviders[res.URL] = fp
			mu.Unlock()
			return fp, nil
		},
		OfficialStarter: func(ctx context.Context, cfg config.CloudflareConfig, cb OfficialRelayCallbacks) (OfficialRelayRunner, error) {
			r := &fakeOfficialRunner{}
			mu.Lock()
			officialRunners = append(officialRunners, r)
			mu.Unlock()
			cb.OnStatus(RelayStatusConnected, "https://r-deadbeef.hk1.multigravity.app", "r-deadbeef.hk1.multigravity.app", "hk1", "")
			return r, nil
		},
	})
	if err != nil {
		t.Fatalf("NewRelayManager: %v", err)
	}
	defer mgr.StopAll()

	// Seed check: env-custom enabled, official reserved & disabled by default when env BYO-Relay is present.
	snap := mgr.Snapshot()
	if len(snap.Nodes) != 2 {
		t.Fatalf("expected 2 nodes (official + env-custom), got %d", len(snap.Nodes))
	}
	if snap.Nodes[0].ID != OfficialRelayNodeID || !snap.Nodes[0].Builtin || snap.Nodes[0].Enabled {
		t.Fatalf("unexpected official node: %+v", snap.Nodes[0])
	}
	if snap.Nodes[1].ID != EnvCustomRelayNodeID || !snap.Nodes[1].Enabled || !snap.Nodes[1].HasToken {
		t.Fatalf("unexpected env-custom node: %+v", snap.Nodes[1])
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)

	// Wait briefly for env-custom to connect
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if s := mgr.Snapshot(); s.Nodes[1].Status == RelayStatusConnected {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := mgr.Snapshot().Nodes[1].Status; got != RelayStatusConnected {
		t.Fatalf("expected env-custom connected, got %q", got)
	}

	// Enable built-in official relay CONCURRENTLY with env-custom
	enableTrue := true
	snap, offNode, err := mgr.UpdateNode(RelayNodeUpsertRequest{ID: OfficialRelayNodeID, Enabled: &enableTrue})
	if err != nil {
		t.Fatalf("enable official: %v", err)
	}
	if !offNode.Enabled {
		t.Fatalf("expected official enabled")
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if s := mgr.Snapshot(); s.Nodes[0].Status == RelayStatusConnected {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	snap = mgr.Snapshot()
	if snap.Nodes[0].Status != RelayStatusConnected || snap.Nodes[0].PublicURL != "https://r-deadbeef.hk1.multigravity.app" {
		t.Fatalf("official did not connect concurrently: %+v", snap.Nodes[0])
	}
	mu.Lock()
	if len(lastHosts) != 2 {
		t.Fatalf("expected 2 enabled relay hosts advertised, got %v", lastHosts)
	}
	mu.Unlock()

	// Add a 2nd custom BYO-Relay (auto-deriving publicUrl from token) + a direct_url node
	_, byo2, err := mgr.AddNode(RelayNodeUpsertRequest{
		Name:     "HK VPS",
		Endpoint: "https://ctl-hk.example.test",
		Token:    makeTestRelayToken("hk.example.test"),
	})
	if err != nil {
		t.Fatalf("AddNode byo2: %v", err)
	}
	if byo2.Kind != RelayKindByoRelay || byo2.PublicURL != "https://hk.example.test" || byo2.Endpoint != "wss://ctl-hk.example.test/_mgy_tunnel" || !byo2.HasToken {
		t.Fatalf("unexpected byo2: %+v", byo2)
	}

	_, dirNode, err := mgr.AddNode(RelayNodeUpsertRequest{
		Name:      "Direct Backup",
		PublicURL: "backup.example.test",
	})
	if err != nil {
		t.Fatalf("AddNode direct_url: %v", err)
	}
	if dirNode.Kind != RelayKindDirectURL || dirNode.PublicURL != "https://backup.example.test" || dirNode.Status != RelayStatusReady {
		t.Fatalf("unexpected direct node: %+v", dirNode)
	}

	// Updating byo2 name without passing token must preserve existing token
	_, byo2Updated, err := mgr.UpdateNode(RelayNodeUpsertRequest{
		ID:   byo2.ID,
		Name: "HK VPS Primary",
	})
	if err != nil {
		t.Fatalf("UpdateNode name only: %v", err)
	}
	if byo2Updated.Name != "HK VPS Primary" || !byo2Updated.HasToken {
		t.Fatalf("expected token preserved on rename: %+v", byo2Updated)
	}

	// Deleting official must be rejected
	if _, err := mgr.DeleteNode(OfficialRelayNodeID); err != ErrCannotDeleteOfficial {
		t.Fatalf("expected ErrCannotDeleteOfficial, got %v", err)
	}

	// Disabling official stops its runner after grace delay
	enableFalse := false
	if _, _, err := mgr.UpdateNode(RelayNodeUpsertRequest{ID: OfficialRelayNodeID, Enabled: &enableFalse}); err != nil {
		t.Fatalf("disable official: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	if len(officialRunners) != 1 || officialRunners[0].stopped.Load() == 0 {
		t.Fatalf("expected official runner stopped")
	}
	mu.Unlock()

	// HTTP handler contract: GET must never leak raw token strings
	rec := httptest.NewRecorder()
	mgr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gateway/relays", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /gateway/relays status=%d body=%s", rec.Code, rec.Body.String())
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("fakesig")) {
		t.Fatalf("GET /gateway/relays leaked raw relay token!")
	}

	// Reload from disk preserves all nodes and officialEnabled=false
	mgr2, err := NewRelayManager(RelayManagerOptions{
		StorePath:    storePath,
		AllowTunnels: false,
		CFConfig:     config.CloudflareConfig{Enabled: true},
		EnvCustomRelay: config.CustomRelayConfig{
			Endpoint:  "wss://ctl.example.test/_mgy_tunnel",
			Token:     makeTestRelayToken("frp.example.test"),
			PublicURL: "https://frp.example.test",
		},
	})
	if err != nil {
		t.Fatalf("reload NewRelayManager: %v", err)
	}
	snap2 := mgr2.Snapshot()
	if len(snap2.Nodes) != 4 {
		t.Fatalf("expected 4 persisted nodes after reload, got %d", len(snap2.Nodes))
	}
	if snap2.Nodes[0].Enabled {
		t.Fatalf("expected officialEnabled=false persisted across reload")
	}
}

func TestRelayManager_CustomPortAndTailscaleNormalization(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "relays.json")
	mgr, err := NewRelayManager(RelayManagerOptions{
		StorePath:    storePath,
		AllowTunnels: false,
		CFConfig:     config.CloudflareConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("NewRelayManager: %v", err)
	}

	_, customPort, err := mgr.AddNode(RelayNodeUpsertRequest{
		PublicURL: ` "node.example.test:20000/" `,
	})
	if err != nil {
		t.Fatalf("AddNode customPort: %v", err)
	}
	if customPort.PublicURL != "https://node.example.test:20000" || customPort.Name != "node.example.test:20000" {
		t.Fatalf("unexpected customPort node: %+v", customPort)
	}

	_, tsNode, err := mgr.AddNode(RelayNodeUpsertRequest{
		PublicURL: "100.88.12.34:58900",
	})
	if err != nil {
		t.Fatalf("AddNode tailscale: %v", err)
	}
	if tsNode.PublicURL != "http://100.88.12.34:58900" || tsNode.Name != "100.88.12.34:58900" {
		t.Fatalf("unexpected tailscale node: %+v", tsNode)
	}

	// Same host with default HTTPS port vs :20000 must be treated as distinct URLs
	if _, _, err := mgr.AddNode(RelayNodeUpsertRequest{
		PublicURL: "https://node.example.test",
	}); err != nil {
		t.Fatalf("expected distinct port URL allowed: %v", err)
	}
}
