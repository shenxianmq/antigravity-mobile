package tunnel

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"antigravity-mobile/internal/config"
	"antigravity-mobile/internal/relay"
)

// RelayNodeKind classifies a managed relay/public entry node.
type RelayNodeKind string

const (
	// RelayKindOfficial is the built-in reserved Multigravity official multi-VPS relay pool.
	RelayKindOfficial RelayNodeKind = "official"
	// RelayKindByoRelay is a self-hosted mgy-relay instance driven by a gateway-managed reverse tunnel.
	RelayKindByoRelay RelayNodeKind = "byo_relay"
	// RelayKindDirectURL is a public entry URL (reverse proxy / FRP HTTP / DDNS / Tailscale) without an outbound mgy-relay tunnel.
	RelayKindDirectURL RelayNodeKind = "direct_url"

	// OfficialRelayNodeID is the fixed reserved ID for the built-in official relay item.
	OfficialRelayNodeID = "official"
	// EnvCustomRelayNodeID is the stable ID seeded from MGY_CUSTOM_RELAY_* environment variables.
	EnvCustomRelayNodeID = "env-custom"
)

const (
	RelayStatusConnected  = "connected"
	RelayStatusConnecting = "connecting"
	RelayStatusDisabled   = "disabled"
	RelayStatusError      = "error"
	RelayStatusReady      = "ready"
)

var (
	ErrRelayNotFound        = errors.New("relay node not found")
	ErrCannotDeleteOfficial = errors.New("cannot delete built-in official relay node")
	ErrInvalidRelayConfig   = errors.New("invalid relay node configuration")
	ErrDuplicateRelayURL    = errors.New("duplicate relay public URL")
)

// RelayNodeConfig is persisted in ~/.multigravity/relays.json (0600).
type RelayNodeConfig struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	Kind      RelayNodeKind `json:"kind"`
	PublicURL string        `json:"public_url"`
	Endpoint  string        `json:"endpoint,omitempty"`
	Token     string        `json:"token,omitempty"`
	Enabled   bool          `json:"enabled"`
	FromEnv   bool          `json:"from_env,omitempty"`
	CreatedAt int64         `json:"created_at,omitempty"`
	UpdatedAt int64         `json:"updated_at,omitempty"`
}

type relayStoreDisk struct {
	Version         int               `json:"version"`
	OfficialEnabled *bool             `json:"official_enabled,omitempty"`
	EnvFingerprint  string            `json:"env_fingerprint,omitempty"`
	Nodes           []RelayNodeConfig `json:"nodes"`
}

// RelayNodeView is the sanitized API representation returned to clients (never exposes Token).
type RelayNodeView struct {
	ID           string        `json:"id"`
	Name         string        `json:"name"`
	Kind         RelayNodeKind `json:"kind"`
	Builtin      bool          `json:"builtin"`
	FromEnv      bool          `json:"fromEnv,omitempty"`
	Enabled      bool          `json:"enabled"`
	PublicURL    string        `json:"publicUrl"`
	Endpoint     string        `json:"endpoint,omitempty"`
	HasToken     bool          `json:"hasToken"`
	ActiveNodeID string        `json:"activeNodeId,omitempty"`
	Status       string        `json:"status"`
	LastError    string        `json:"lastError,omitempty"`
}

// RelaysSnapshot is returned by GET/POST/PUT/DELETE /gateway/relays.
type RelaysSnapshot struct {
	Rev   int64           `json:"rev"`
	Nodes []RelayNodeView `json:"nodes"`
}

// RelayNodeUpsertRequest is the JSON payload for POST / PUT /gateway/relays.
type RelayNodeUpsertRequest struct {
	ID        string        `json:"id,omitempty"`
	Name      string        `json:"name,omitempty"`
	Kind      RelayNodeKind `json:"kind,omitempty"`
	PublicURL string        `json:"publicUrl,omitempty"`
	Endpoint  string        `json:"endpoint,omitempty"`
	Token     string        `json:"token,omitempty"`
	Enabled   *bool         `json:"enabled,omitempty"`
}

// OfficialRelayCallbacks bridges live official relay status updates back into RelayManager.
type OfficialRelayCallbacks struct {
	OnStatus func(status, publicURL, subdomain, activeNodeID, lastErr string)
}

// OfficialRelayRunner owns a single start/stop lifecycle of the built-in official relay tunnel.
type OfficialRelayRunner interface {
	Stop()
}

// RelayManagerOptions configures RelayManager.
type RelayManagerOptions struct {
	StorePath      string
	RelayListener  *relay.StreamListener
	LocalWSAddr    func() string
	CFConfig       config.CloudflareConfig
	EnvCustomRelay config.CustomRelayConfig
	AllowTunnels   bool
	Logger         *slog.Logger

	// StopGraceDelay defers stopping an old tunnel slightly during live HTTP mutations so an
	// in-flight HTTP response traveling through that very tunnel can flush cleanly.
	StopGraceDelay time.Duration

	// OnPrimaryChanged is called whenever the preferred primary advertised cloud endpoint changes.
	OnPrimaryChanged func(publicURL, subdomain, mode string)
	// OnRelayHostsChanged is called with all currently enabled relay URLs (both custom and official).
	OnRelayHostsChanged func(urls []string)
	// OnOfficialConnected is called when the official relay pool connects to a node.
	OnOfficialConnected func(subdomain string)

	// CustomProviderFactory creates a tunnel.Provider for a custom BYO-Relay node (default: NewProviderWithOptions).
	CustomProviderFactory func(ctx context.Context, res *CFTunnelResult, opts ProviderOptions) (Provider, error)
	// OfficialStarter starts the built-in official relay tunnel lifecycle for ctx.
	OfficialStarter func(ctx context.Context, cfg config.CloudflareConfig, cb OfficialRelayCallbacks) (OfficialRelayRunner, error)
}

type managedCustomRuntime struct {
	cancel    context.CancelFunc
	prov      Provider
	status    string
	lastError string
}

type officialRuntime struct {
	cancel       context.CancelFunc
	runner       OfficialRelayRunner
	status       string
	publicURL    string
	subdomain    string
	activeNodeID string
	lastError    string
}

// RelayManager supervises the built-in reserved official relay plus any number of user-defined
// custom relay nodes (both active mgy-relay reverse tunnels and direct public entry URLs),
// persisting changes atomically to ~/.multigravity/relays.json with hot start/stop support.
type RelayManager struct {
	opts      RelayManagerOptions
	storePath string
	logger    *slog.Logger

	mu              sync.Mutex
	started         bool
	parentCtx       context.Context
	rev             int64
	officialEnabled bool
	envFingerprint  string
	nodes           []RelayNodeConfig
	customRun       map[string]*managedCustomRuntime
	officialRun     officialRuntime
}

// DefaultRelayStorePath returns ~/.multigravity/relays.json.
func DefaultRelayStorePath() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "relays.json"
	}
	return filepath.Join(home, ".multigravity", "relays.json")
}

// ResolveCustomRelayResult validates and resolves a CustomRelayConfig into a CFTunnelResult.
func ResolveCustomRelayResult(cfg config.CustomRelayConfig) (*CFTunnelResult, error) {
	if !cfg.Enabled() {
		return nil, fmt.Errorf("both relay endpoint and token are required")
	}
	endpoint, err := normalizeRelayEndpoint(cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	publicURL, subdomain, err := resolveCustomPublicURL(cfg.PublicURL, cfg.Token)
	if err != nil {
		return nil, err
	}
	return &CFTunnelResult{
		Success:       true,
		Mode:          ModeRelayV1,
		RelayEndpoint: endpoint,
		Subdomain:     subdomain,
		URL:           publicURL,
		Token:         strings.TrimSpace(cfg.Token),
		Region:        "custom",
	}, nil
}

func cleanInputString(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, `"'`+"`")
	return strings.TrimSpace(s)
}

func isPrivateOrTailscaleHostString(rawHostPort string) bool {
	host := strings.TrimSpace(rawHostPort)
	if idx := strings.IndexByte(host, '/'); idx >= 0 {
		host = host[:idx]
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	if host == "" {
		return false
	}
	if host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".ts.net") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil && ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
		return true // RFC 6598 Tailscale CGNAT 100.64.0.0/10
	}
	return false
}

func normalizeRelayEndpoint(raw string) (string, error) {
	ep := cleanInputString(raw)
	if ep == "" {
		return "", fmt.Errorf("relay endpoint is required")
	}
	lower := strings.ToLower(ep)
	switch {
	case strings.HasPrefix(lower, "https://"):
		ep = "wss://" + ep[len("https://"):]
	case strings.HasPrefix(lower, "http://"):
		ep = "ws://" + ep[len("http://"):]
	case !strings.HasPrefix(lower, "wss://") && !strings.HasPrefix(lower, "ws://"):
		if isPrivateOrTailscaleHostString(ep) {
			ep = "ws://" + ep
		} else {
			ep = "wss://" + ep
		}
	}
	trimmed := strings.TrimRight(ep, "/")
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Hostname() == "" {
		return "", fmt.Errorf("invalid relay endpoint %q", raw)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "ws" && scheme != "wss" {
		return "", fmt.Errorf("unsupported relay endpoint scheme %q", parsed.Scheme)
	}
	if parsed.Path == "" || parsed.Path == "/" {
		parsed.Path = "/_mgy_tunnel"
	}
	return parsed.String(), nil
}

func normalizePublicRelayURL(raw string) (string, string, error) {
	s := cleanInputString(raw)
	if s == "" {
		return "", "", fmt.Errorf("public URL is required")
	}
	if !strings.Contains(s, "://") {
		if isPrivateOrTailscaleHostString(s) {
			s = "http://" + s
		} else {
			s = "https://" + s
		}
	}
	parsed, err := url.Parse(strings.TrimRight(s, "/"))
	if err != nil || parsed.Hostname() == "" {
		return "", "", fmt.Errorf("invalid public URL %q", raw)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", "", fmt.Errorf("public URL must use http or https")
	}
	if parsed.User != nil {
		return "", "", fmt.Errorf("public URL must not contain credentials")
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	parsed.Scheme = scheme
	parsed.Fragment = ""
	parsed.RawQuery = ""
	clean := strings.TrimRight(parsed.String(), "/")
	return clean, host, nil
}

func resolveCustomPublicURL(rawPublicURL, token string) (string, string, error) {
	if strings.TrimSpace(rawPublicURL) != "" {
		return normalizePublicRelayURL(rawPublicURL)
	}
	claims, err := relay.PeekTokenClaims(strings.TrimSpace(token))
	if err != nil {
		return "", "", fmt.Errorf("could not parse relay token (%w); specify publicUrl explicitly", err)
	}
	sub := strings.ToLower(strings.TrimSpace(claims.Domain))
	if sub == "" {
		return "", "", fmt.Errorf("relay token missing domain claim; specify publicUrl explicitly")
	}
	return "https://" + sub, sub, nil
}

func computeEnvCustomFingerprint(cfg config.CustomRelayConfig) string {
	if !cfg.Enabled() {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(cfg.Endpoint) + "|" + strings.TrimSpace(cfg.PublicURL) + "|" + strings.TrimSpace(cfg.Token)))
	return hex.EncodeToString(sum[:12])
}

func generateRelayNodeID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "custom-" + hex.EncodeToString(b[:])
}

// NewRelayManager loads ~/.multigravity/relays.json (seeding from MGY_CUSTOM_RELAY_* if needed).
func NewRelayManager(opts RelayManagerOptions) (*RelayManager, error) {
	storePath := strings.TrimSpace(opts.StorePath)
	if storePath == "" {
		storePath = DefaultRelayStorePath()
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if opts.StopGraceDelay <= 0 {
		opts.StopGraceDelay = 400 * time.Millisecond
	}
	if opts.CustomProviderFactory == nil {
		opts.CustomProviderFactory = func(ctx context.Context, res *CFTunnelResult, pOpts ProviderOptions) (Provider, error) {
			return NewProviderWithOptions(ctx, res, &opts.CFConfig, pOpts)
		}
	}

	m := &RelayManager{
		opts:      opts,
		storePath: storePath,
		logger:    logger,
		rev:       1,
		customRun: make(map[string]*managedCustomRuntime),
		officialRun: officialRuntime{
			status: RelayStatusDisabled,
		},
	}

	if err := m.loadAndSeedLocked(); err != nil {
		return nil, err
	}
	m.notifyEndpointsSnapshotLocked()
	return m, nil
}

func (m *RelayManager) loadAndSeedLocked() error {
	envFP := computeEnvCustomFingerprint(m.opts.EnvCustomRelay)
	var envRes *CFTunnelResult
	if m.opts.EnvCustomRelay.Enabled() {
		var err error
		envRes, err = ResolveCustomRelayResult(m.opts.EnvCustomRelay)
		if err != nil {
			return fmt.Errorf("invalid MGY_CUSTOM_RELAY_* configuration: %w", err)
		}
	}

	data, readErr := os.ReadFile(m.storePath)
	fileExisted := readErr == nil && len(strings.TrimSpace(string(data))) > 0
	var disk relayStoreDisk
	if fileExisted {
		if err := json.Unmarshal(data, &disk); err != nil {
			m.logger.Warn("⚠️  [Relays] 解析 relays.json 失败，将按默认配置重建", "path", m.storePath, "err", err)
			fileExisted = false
		}
	}

	needsSave := false
	if !fileExisted {
		if envRes != nil {
			m.officialEnabled = false
			now := time.Now().Unix()
			m.nodes = []RelayNodeConfig{{
				ID:        EnvCustomRelayNodeID,
				Name:      "自建中继",
				Kind:      RelayKindByoRelay,
				PublicURL: envRes.URL,
				Endpoint:  envRes.RelayEndpoint,
				Token:     envRes.Token,
				Enabled:   true,
				FromEnv:   true,
				CreatedAt: now,
				UpdatedAt: now,
			}}
			m.envFingerprint = envFP
			needsSave = true
		} else {
			m.officialEnabled = m.opts.CFConfig.Enabled
			m.nodes = nil
			m.envFingerprint = ""
		}
	} else {
		if disk.OfficialEnabled != nil {
			m.officialEnabled = *disk.OfficialEnabled
		} else {
			m.officialEnabled = m.opts.CFConfig.Enabled && envRes == nil
		}
		m.envFingerprint = disk.EnvFingerprint
		m.nodes = make([]RelayNodeConfig, 0, len(disk.Nodes))
		for _, n := range disk.Nodes {
			if strings.TrimSpace(n.ID) == "" || n.ID == OfficialRelayNodeID {
				continue
			}
			if n.Kind != RelayKindByoRelay && n.Kind != RelayKindDirectURL {
				if strings.TrimSpace(n.Endpoint) != "" && strings.TrimSpace(n.Token) != "" {
					n.Kind = RelayKindByoRelay
				} else {
					n.Kind = RelayKindDirectURL
				}
			}
			m.nodes = append(m.nodes, n)
		}

		// Sync .env custom relay changes cleanly when user modifies ~/.multigravity/.env.
		if envRes != nil && envFP != "" && envFP != m.envFingerprint {
			foundIdx := -1
			for i := range m.nodes {
				if m.nodes[i].ID == EnvCustomRelayNodeID {
					foundIdx = i
					break
				}
			}
			now := time.Now().Unix()
			if foundIdx >= 0 {
				m.nodes[foundIdx].Kind = RelayKindByoRelay
				m.nodes[foundIdx].PublicURL = envRes.URL
				m.nodes[foundIdx].Endpoint = envRes.RelayEndpoint
				m.nodes[foundIdx].Token = envRes.Token
				m.nodes[foundIdx].FromEnv = true
				m.nodes[foundIdx].UpdatedAt = now
			} else {
				m.nodes = append([]RelayNodeConfig{{
					ID:        EnvCustomRelayNodeID,
					Name:      "自建中继",
					Kind:      RelayKindByoRelay,
					PublicURL: envRes.URL,
					Endpoint:  envRes.RelayEndpoint,
					Token:     envRes.Token,
					Enabled:   true,
					FromEnv:   true,
					CreatedAt: now,
					UpdatedAt: now,
				}}, m.nodes...)
			}
			m.envFingerprint = envFP
			needsSave = true
		} else if envRes == nil && m.envFingerprint != "" {
			for i := range m.nodes {
				if m.nodes[i].FromEnv {
					m.nodes[i].FromEnv = false
				}
			}
			m.envFingerprint = ""
			needsSave = true
		}
	}

	// Preload cached official URL for initial banner/UI before live tunnel connects.
	if m.officialEnabled {
		if cached := LoadCachedTunnelResult(); cached != nil && strings.TrimSpace(cached.URL) != "" {
			m.officialRun.publicURL = strings.TrimRight(strings.TrimSpace(cached.URL), "/")
			m.officialRun.subdomain = strings.ToLower(strings.TrimSpace(cached.Subdomain))
		}
		m.officialRun.status = RelayStatusConnecting
	} else {
		m.officialRun.status = RelayStatusDisabled
	}

	if needsSave {
		_ = m.persistLocked()
	}
	return nil
}

func (m *RelayManager) persistLocked() error {
	if strings.TrimSpace(m.storePath) == "" {
		return nil
	}
	dir := filepath.Dir(m.storePath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	off := m.officialEnabled
	doc := relayStoreDisk{
		Version:         1,
		OfficialEnabled: &off,
		EnvFingerprint:  m.envFingerprint,
		Nodes:           m.nodes,
	}
	if doc.Nodes == nil {
		doc.Nodes = []RelayNodeConfig{}
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	tmpPath := m.storePath + ".tmp"
	if err := os.WriteFile(tmpPath, raw, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, m.storePath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// Start launches all currently enabled tunnels (official + custom BYO-Relays).
func (m *RelayManager) Start(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.started {
		return
	}
	m.started = true
	m.parentCtx = ctx
	if !m.opts.AllowTunnels {
		return
	}
	if m.officialEnabled {
		m.startOfficialLocked()
	}
	for _, node := range m.nodes {
		if node.Enabled && node.Kind == RelayKindByoRelay {
			m.startCustomTunnelLocked(node)
		}
	}
}

// StopAll synchronously terminates all active official and custom tunnels.
func (m *RelayManager) StopAll() {
	m.mu.Lock()
	offCancel := m.officialRun.cancel
	offRunner := m.officialRun.runner
	m.officialRun.cancel = nil
	m.officialRun.runner = nil
	if m.officialEnabled {
		m.officialRun.status = RelayStatusDisabled
	}
	customs := make([]*managedCustomRuntime, 0, len(m.customRun))
	for id, rt := range m.customRun {
		customs = append(customs, rt)
		delete(m.customRun, id)
	}
	m.started = false
	m.mu.Unlock()

	if offCancel != nil {
		offCancel()
	}
	if offRunner != nil {
		offRunner.Stop()
	}
	for _, rt := range customs {
		if rt.cancel != nil {
			rt.cancel()
		}
		if rt.prov != nil {
			rt.prov.Stop()
		}
	}
}

// PrimaryEndpoint returns the current primary advertised cloud URL, subdomain, and mode.
func (m *RelayManager) PrimaryEndpoint() (publicURL, subdomain, mode string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.selectPrimaryLocked()
}

// OfficialEnabled reports whether the built-in official relay is currently enabled.
func (m *RelayManager) OfficialEnabled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.officialEnabled
}

// HasEnabledCustomRelay reports whether any custom relay node is enabled.
func (m *RelayManager) HasEnabledCustomRelay() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, n := range m.nodes {
		if n.Enabled && strings.TrimSpace(n.PublicURL) != "" {
			return true
		}
	}
	return false
}

func (m *RelayManager) selectPrimaryLocked() (publicURL, subdomain, mode string) {
	// 1. Prefer first enabled & connected custom BYO-Relay
	for _, n := range m.nodes {
		if !n.Enabled || n.Kind != RelayKindByoRelay || strings.TrimSpace(n.PublicURL) == "" {
			continue
		}
		if rt := m.customRun[n.ID]; rt != nil && rt.status == RelayStatusConnected {
			return n.PublicURL, extractHostFromURL(n.PublicURL), ModeRelayV1
		}
	}
	// 2. Next prefer first enabled custom BYO-Relay (even while connecting at boot)
	for _, n := range m.nodes {
		if !n.Enabled || n.Kind != RelayKindByoRelay || strings.TrimSpace(n.PublicURL) == "" {
			continue
		}
		return n.PublicURL, extractHostFromURL(n.PublicURL), ModeRelayV1
	}
	// 3. Official relay when enabled
	if m.officialEnabled && strings.TrimSpace(m.officialRun.publicURL) != "" {
		sub := m.officialRun.subdomain
		if sub == "" {
			sub = extractHostFromURL(m.officialRun.publicURL)
		}
		return m.officialRun.publicURL, sub, ModeRelayV1
	}
	// 4. First enabled custom direct_url
	for _, n := range m.nodes {
		if !n.Enabled || strings.TrimSpace(n.PublicURL) == "" {
			continue
		}
		return n.PublicURL, extractHostFromURL(n.PublicURL), ModeRelayV1
	}
	return "", "", ""
}

func (m *RelayManager) enabledRelayURLsLocked() []string {
	var out []string
	seen := make(map[string]bool)
	add := func(u string) {
		clean := strings.TrimRight(strings.TrimSpace(u), "/")
		if clean == "" {
			return
		}
		key := strings.ToLower(clean)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, clean)
	}
	for _, n := range m.nodes {
		if n.Enabled {
			add(n.PublicURL)
		}
	}
	if m.officialEnabled {
		add(m.officialRun.publicURL)
	}
	return out
}

func (m *RelayManager) notifyEndpointsSnapshotLocked() {
	pubURL, sub, mode := m.selectPrimaryLocked()
	allURLs := m.enabledRelayURLsLocked()
	onPrimary := m.opts.OnPrimaryChanged
	onHosts := m.opts.OnRelayHostsChanged
	// Call hooks outside lock? These callbacks only acquire authHandler's leaf mutex (no cycle),
	// so invoking synchronously keeps authHandler immediately consistent before returning to callers.
	if onHosts != nil {
		onHosts(allURLs)
	}
	if onPrimary != nil {
		onPrimary(pubURL, sub, mode)
	}
}

func (m *RelayManager) startOfficialLocked() {
	if !m.started || !m.opts.AllowTunnels || m.parentCtx == nil {
		return
	}
	if m.officialRun.cancel != nil {
		return // already running
	}
	if m.opts.OfficialStarter == nil {
		m.officialRun.status = RelayStatusError
		m.officialRun.lastError = "official relay starter not configured"
		return
	}

	ctx, cancel := context.WithCancel(m.parentCtx)
	m.officialRun.cancel = cancel
	m.officialRun.status = RelayStatusConnecting
	m.officialRun.lastError = ""
	if m.officialRun.publicURL == "" {
		if cached := LoadCachedTunnelResult(); cached != nil && strings.TrimSpace(cached.URL) != "" {
			m.officialRun.publicURL = strings.TrimRight(strings.TrimSpace(cached.URL), "/")
			m.officialRun.subdomain = strings.ToLower(strings.TrimSpace(cached.Subdomain))
		}
	}

	cb := OfficialRelayCallbacks{
		OnStatus: func(status, publicURL, subdomain, activeNodeID, lastErr string) {
			m.mu.Lock()
			if m.officialRun.cancel == nil || ctx.Err() != nil {
				m.mu.Unlock()
				return
			}
			if status != "" {
				m.officialRun.status = status
			}
			if strings.TrimSpace(publicURL) != "" {
				m.officialRun.publicURL = strings.TrimRight(strings.TrimSpace(publicURL), "/")
			}
			if strings.TrimSpace(subdomain) != "" {
				m.officialRun.subdomain = strings.ToLower(strings.TrimSpace(subdomain))
			} else if m.officialRun.publicURL != "" {
				m.officialRun.subdomain = extractHostFromURL(m.officialRun.publicURL)
			}
			if activeNodeID != "" {
				m.officialRun.activeNodeID = activeNodeID
			}
			m.officialRun.lastError = lastErr
			m.rev++
			m.notifyEndpointsSnapshotLocked()
			onConn := m.opts.OnOfficialConnected
			sub := m.officialRun.subdomain
			m.mu.Unlock()

			if status == RelayStatusConnected && sub != "" && onConn != nil {
				onConn(sub)
			}
		},
	}

	go func() {
		runner, err := m.opts.OfficialStarter(ctx, m.opts.CFConfig, cb)
		m.mu.Lock()
		defer m.mu.Unlock()
		if ctx.Err() != nil || m.officialRun.cancel == nil {
			if runner != nil {
				go runner.Stop()
			}
			return
		}
		if err != nil {
			m.officialRun.status = RelayStatusError
			m.officialRun.lastError = err.Error()
			m.rev++
			return
		}
		m.officialRun.runner = runner
	}()
}

func (m *RelayManager) stopOfficialLocked(grace bool) {
	cancel := m.officialRun.cancel
	runner := m.officialRun.runner
	m.officialRun.cancel = nil
	m.officialRun.runner = nil
	m.officialRun.status = RelayStatusDisabled
	m.officialRun.lastError = ""
	if cancel == nil && runner == nil {
		return
	}
	stopFn := func() {
		if grace && m.opts.StopGraceDelay > 0 {
			time.Sleep(m.opts.StopGraceDelay)
		}
		if cancel != nil {
			cancel()
		}
		if runner != nil {
			runner.Stop()
		}
	}
	go stopFn()
}

func (m *RelayManager) startCustomTunnelLocked(node RelayNodeConfig) {
	if !m.started || !m.opts.AllowTunnels || m.parentCtx == nil || node.Kind != RelayKindByoRelay {
		return
	}
	res, err := ResolveCustomRelayResult(config.CustomRelayConfig{
		Endpoint:  node.Endpoint,
		Token:     node.Token,
		PublicURL: node.PublicURL,
	})
	if err != nil {
		m.customRun[node.ID] = &managedCustomRuntime{
			status:    RelayStatusError,
			lastError: err.Error(),
		}
		return
	}

	ctx, cancel := context.WithCancel(m.parentCtx)
	rt := &managedCustomRuntime{
		cancel: cancel,
		status: RelayStatusConnecting,
	}
	m.customRun[node.ID] = rt

	localAddr := "127.0.0.1:58900"
	if m.opts.LocalWSAddr != nil {
		if a := strings.TrimSpace(m.opts.LocalWSAddr()); a != "" {
			localAddr = a
		}
	}

	go func(nodeID, nodeName string, resCopy *CFTunnelResult) {
		prov, pErr := m.opts.CustomProviderFactory(ctx, resCopy, ProviderOptions{
			RelayListener: m.opts.RelayListener,
			LocalAddr:     localAddr,
			OnConnected: func(_ relay.NodeConfig) {
				m.mu.Lock()
				if cur := m.customRun[nodeID]; cur == rt && ctx.Err() == nil {
					cur.status = RelayStatusConnected
					cur.lastError = ""
					m.rev++
					m.notifyEndpointsSnapshotLocked()
				}
				m.mu.Unlock()
				m.logger.Info("✅ [BYO-Relay] 自建 E2EE 中继隧道已连接", "id", nodeID, "name", nodeName, "url", resCopy.URL)
			},
			OnAllFailed: func() {
				m.mu.Lock()
				if cur := m.customRun[nodeID]; cur == rt && ctx.Err() == nil {
					cur.status = RelayStatusError
					cur.lastError = "relay unreachable, retrying"
					m.rev++
				}
				m.mu.Unlock()
			},
		})
		if pErr != nil {
			m.mu.Lock()
			if cur := m.customRun[nodeID]; cur == rt && ctx.Err() == nil {
				cur.status = RelayStatusError
				cur.lastError = pErr.Error()
				m.rev++
			}
			m.mu.Unlock()
			return
		}
		if sErr := prov.Start(ctx); sErr != nil {
			m.mu.Lock()
			if cur := m.customRun[nodeID]; cur == rt && ctx.Err() == nil {
				cur.status = RelayStatusError
				cur.lastError = sErr.Error()
				m.rev++
			}
			m.mu.Unlock()
			return
		}
		m.mu.Lock()
		if cur := m.customRun[nodeID]; cur != rt || ctx.Err() != nil {
			m.mu.Unlock()
			prov.Stop()
			return
		}
		rt.prov = prov
		m.mu.Unlock()
	}(node.ID, node.Name, res)
}

func (m *RelayManager) stopCustomTunnelLocked(id string, grace bool) {
	rt, ok := m.customRun[id]
	if !ok {
		return
	}
	delete(m.customRun, id)
	go func() {
		if grace && m.opts.StopGraceDelay > 0 {
			time.Sleep(m.opts.StopGraceDelay)
		}
		if rt.cancel != nil {
			rt.cancel()
		}
		if rt.prov != nil {
			rt.prov.Stop()
		}
	}()
}

// Snapshot returns the current sanitized view of all relay nodes (official reserved item first).
func (m *RelayManager) Snapshot() RelaysSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snapshotLocked()
}

func (m *RelayManager) snapshotLocked() RelaysSnapshot {
	views := make([]RelayNodeView, 0, len(m.nodes)+1)

	offStatus := m.officialRun.status
	if !m.officialEnabled {
		offStatus = RelayStatusDisabled
	} else if offStatus == "" {
		offStatus = RelayStatusConnecting
	}
	views = append(views, RelayNodeView{
		ID:           OfficialRelayNodeID,
		Name:         "官方中继",
		Kind:         RelayKindOfficial,
		Builtin:      true,
		Enabled:      m.officialEnabled,
		PublicURL:    m.officialRun.publicURL,
		HasToken:     false,
		ActiveNodeID: m.officialRun.activeNodeID,
		Status:       offStatus,
		LastError:    m.officialRun.lastError,
	})

	for _, n := range m.nodes {
		views = append(views, m.nodeViewLocked(n))
	}
	return RelaysSnapshot{
		Rev:   m.rev,
		Nodes: views,
	}
}

func (m *RelayManager) nodeViewLocked(n RelayNodeConfig) RelayNodeView {
	status := RelayStatusDisabled
	lastErr := ""
	if n.Enabled {
		if n.Kind == RelayKindDirectURL {
			status = RelayStatusReady
		} else if rt := m.customRun[n.ID]; rt != nil {
			status = rt.status
			lastErr = rt.lastError
		} else if !m.started {
			status = RelayStatusConnecting
		} else {
			status = RelayStatusConnecting
		}
	}
	return RelayNodeView{
		ID:        n.ID,
		Name:      n.Name,
		Kind:      n.Kind,
		Builtin:   false,
		FromEnv:   n.FromEnv,
		Enabled:   n.Enabled,
		PublicURL: n.PublicURL,
		Endpoint:  n.Endpoint,
		HasToken:  strings.TrimSpace(n.Token) != "",
		Status:    status,
		LastError: lastErr,
	}
}

// AddNode validates, persists, and (if enabled BYO-Relay) hot-starts a new custom relay node.
func (m *RelayManager) AddNode(req RelayNodeUpsertRequest) (RelaysSnapshot, RelayNodeView, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	epRaw := cleanInputString(req.Endpoint)
	tokRaw := cleanInputString(req.Token)
	pubRaw := cleanInputString(req.PublicURL)

	var kind RelayNodeKind
	switch req.Kind {
	case RelayKindByoRelay:
		kind = RelayKindByoRelay
	case RelayKindDirectURL:
		kind = RelayKindDirectURL
	case "":
		if epRaw != "" || tokRaw != "" {
			kind = RelayKindByoRelay
		} else {
			kind = RelayKindDirectURL
		}
	default:
		return RelaysSnapshot{}, RelayNodeView{}, fmt.Errorf("%w: unsupported kind %q", ErrInvalidRelayConfig, req.Kind)
	}

	var (
		pubURL   string
		endpoint string
		token    string
		err      error
	)
	if kind == RelayKindByoRelay {
		if epRaw == "" || tokRaw == "" {
			return RelaysSnapshot{}, RelayNodeView{}, fmt.Errorf("%w: mgy-relay node requires both endpoint and token", ErrInvalidRelayConfig)
		}
		endpoint, err = normalizeRelayEndpoint(epRaw)
		if err != nil {
			return RelaysSnapshot{}, RelayNodeView{}, fmt.Errorf("%w: %v", ErrInvalidRelayConfig, err)
		}
		token = tokRaw
		pubURL, _, err = resolveCustomPublicURL(pubRaw, token)
		if err != nil {
			return RelaysSnapshot{}, RelayNodeView{}, fmt.Errorf("%w: %v", ErrInvalidRelayConfig, err)
		}
	} else {
		pubURL, _, err = normalizePublicRelayURL(pubRaw)
		if err != nil {
			return RelaysSnapshot{}, RelayNodeView{}, fmt.Errorf("%w: %v", ErrInvalidRelayConfig, err)
		}
	}

	if m.hasDuplicatePublicURLLocked(pubURL, "") {
		return RelaysSnapshot{}, RelayNodeView{}, fmt.Errorf("%w: %s", ErrDuplicateRelayURL, pubURL)
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = extractHostPortFromURL(pubURL)
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	now := time.Now().Unix()
	node := RelayNodeConfig{
		ID:        generateRelayNodeID(),
		Name:      name,
		Kind:      kind,
		PublicURL: pubURL,
		Endpoint:  endpoint,
		Token:     token,
		Enabled:   enabled,
		CreatedAt: now,
		UpdatedAt: now,
	}

	m.nodes = append(m.nodes, node)
	m.rev++
	if err := m.persistLocked(); err != nil {
		m.nodes = m.nodes[:len(m.nodes)-1]
		return RelaysSnapshot{}, RelayNodeView{}, err
	}
	if node.Enabled && node.Kind == RelayKindByoRelay {
		m.startCustomTunnelLocked(node)
	}
	m.notifyEndpointsSnapshotLocked()
	return m.snapshotLocked(), m.nodeViewLocked(node), nil
}

// UpdateNode updates an existing node (including toggling the built-in official relay) and hot-applies tunnel changes.
func (m *RelayManager) UpdateNode(req RelayNodeUpsertRequest) (RelaysSnapshot, RelayNodeView, error) {
	id := strings.TrimSpace(req.ID)
	if id == "" {
		return RelaysSnapshot{}, RelayNodeView{}, fmt.Errorf("%w: missing id", ErrInvalidRelayConfig)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if id == OfficialRelayNodeID {
		if req.Enabled == nil {
			return m.snapshotLocked(), m.snapshotLocked().Nodes[0], nil
		}
		want := *req.Enabled
		if want != m.officialEnabled {
			m.officialEnabled = want
			m.rev++
			if err := m.persistLocked(); err != nil {
				m.officialEnabled = !want
				return RelaysSnapshot{}, RelayNodeView{}, err
			}
			if want {
				m.startOfficialLocked()
			} else {
				m.stopOfficialLocked(true)
			}
			m.notifyEndpointsSnapshotLocked()
		}
		snap := m.snapshotLocked()
		return snap, snap.Nodes[0], nil
	}

	idx := -1
	for i := range m.nodes {
		if m.nodes[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return RelaysSnapshot{}, RelayNodeView{}, ErrRelayNotFound
	}

	old := m.nodes[idx]
	updated := old

	if strings.TrimSpace(req.Name) != "" {
		updated.Name = strings.TrimSpace(req.Name)
	}
	if req.Enabled != nil {
		updated.Enabled = *req.Enabled
	}

	// Determine target kind and validate connection params if modified.
	targetKind := old.Kind
	if req.Kind == RelayKindByoRelay || req.Kind == RelayKindDirectURL {
		targetKind = req.Kind
	} else if strings.TrimSpace(req.Endpoint) != "" || strings.TrimSpace(req.Token) != "" {
		targetKind = RelayKindByoRelay
	}
	updated.Kind = targetKind

	if targetKind == RelayKindByoRelay {
		epRaw := strings.TrimSpace(req.Endpoint)
		if epRaw != "" {
			ep, err := normalizeRelayEndpoint(epRaw)
			if err != nil {
				return RelaysSnapshot{}, RelayNodeView{}, fmt.Errorf("%w: %v", ErrInvalidRelayConfig, err)
			}
			updated.Endpoint = ep
		}
		if strings.TrimSpace(req.Token) != "" {
			updated.Token = strings.TrimSpace(req.Token)
		}
		if updated.Endpoint == "" || updated.Token == "" {
			return RelaysSnapshot{}, RelayNodeView{}, fmt.Errorf("%w: mgy-relay node requires both endpoint and token", ErrInvalidRelayConfig)
		}
		pubRaw := strings.TrimSpace(req.PublicURL)
		if pubRaw != "" || strings.TrimSpace(req.Token) != "" || updated.PublicURL == "" {
			pubURL, _, err := resolveCustomPublicURL(pubRaw, updated.Token)
			if err != nil {
				return RelaysSnapshot{}, RelayNodeView{}, fmt.Errorf("%w: %v", ErrInvalidRelayConfig, err)
			}
			updated.PublicURL = pubURL
		}
	} else {
		updated.Endpoint = ""
		updated.Token = ""
		pubRaw := strings.TrimSpace(req.PublicURL)
		if pubRaw != "" {
			pubURL, _, err := normalizePublicRelayURL(pubRaw)
			if err != nil {
				return RelaysSnapshot{}, RelayNodeView{}, fmt.Errorf("%w: %v", ErrInvalidRelayConfig, err)
			}
			updated.PublicURL = pubURL
		}
		if updated.PublicURL == "" {
			return RelaysSnapshot{}, RelayNodeView{}, fmt.Errorf("%w: publicUrl is required", ErrInvalidRelayConfig)
		}
	}

	if m.hasDuplicatePublicURLLocked(updated.PublicURL, updated.ID) {
		return RelaysSnapshot{}, RelayNodeView{}, fmt.Errorf("%w: %s", ErrDuplicateRelayURL, updated.PublicURL)
	}

	updated.UpdatedAt = time.Now().Unix()
	m.nodes[idx] = updated
	m.rev++
	if err := m.persistLocked(); err != nil {
		m.nodes[idx] = old
		return RelaysSnapshot{}, RelayNodeView{}, err
	}

	tunnelChanged := old.Kind != updated.Kind ||
		old.Endpoint != updated.Endpoint ||
		old.Token != updated.Token ||
		old.PublicURL != updated.PublicURL ||
		old.Enabled != updated.Enabled

	if tunnelChanged {
		if old.Kind == RelayKindByoRelay {
			m.stopCustomTunnelLocked(old.ID, true)
		}
		if updated.Enabled && updated.Kind == RelayKindByoRelay {
			m.startCustomTunnelLocked(updated)
		}
	}

	m.notifyEndpointsSnapshotLocked()
	return m.snapshotLocked(), m.nodeViewLocked(updated), nil
}

// DeleteNode removes a custom node and stops its tunnel if active.
func (m *RelayManager) DeleteNode(id string) (RelaysSnapshot, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return RelaysSnapshot{}, fmt.Errorf("%w: missing id", ErrInvalidRelayConfig)
	}
	if id == OfficialRelayNodeID {
		return RelaysSnapshot{}, ErrCannotDeleteOfficial
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	idx := -1
	for i := range m.nodes {
		if m.nodes[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return RelaysSnapshot{}, ErrRelayNotFound
	}

	removed := m.nodes[idx]
	m.nodes = append(m.nodes[:idx], m.nodes[idx+1:]...)
	m.rev++
	if err := m.persistLocked(); err != nil {
		// Restore on disk write failure
		restored := make([]RelayNodeConfig, 0, len(m.nodes)+1)
		restored = append(restored, m.nodes[:idx]...)
		restored = append(restored, removed)
		restored = append(restored, m.nodes[idx:]...)
		m.nodes = restored
		return RelaysSnapshot{}, err
	}

	if removed.Kind == RelayKindByoRelay {
		m.stopCustomTunnelLocked(removed.ID, true)
	}
	m.notifyEndpointsSnapshotLocked()
	return m.snapshotLocked(), nil
}

func (m *RelayManager) hasDuplicatePublicURLLocked(publicURL, excludeID string) bool {
	target := strings.ToLower(strings.TrimRight(strings.TrimSpace(publicURL), "/"))
	if target == "" {
		return false
	}
	for _, n := range m.nodes {
		if excludeID != "" && n.ID == excludeID {
			continue
		}
		if strings.ToLower(strings.TrimRight(strings.TrimSpace(n.PublicURL), "/")) == target {
			return true
		}
	}
	return false
}

func extractHostFromURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	parsed, err := url.Parse(s)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(parsed.Hostname()))
}

func extractHostPortFromURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	parsed, err := url.Parse(s)
	if err != nil {
		return s
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if host == "" {
		return s
	}
	if port := parsed.Port(); port != "" && port != "443" && port != "80" {
		return host + ":" + port
	}
	return host
}

// ServeHTTP handles GET, POST, PUT, DELETE /gateway/relays.
func (m *RelayManager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		_ = json.NewEncoder(w).Encode(m.Snapshot())
	case http.MethodPost:
		var req RelayNodeUpsertRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
			writeRelayJSONError(w, http.StatusBadRequest, "invalid json payload")
			return
		}
		snap, node, err := m.AddNode(req)
		if err != nil {
			writeRelayError(w, err)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(struct {
			Rev   int64           `json:"rev"`
			Node  RelayNodeView   `json:"node"`
			Nodes []RelayNodeView `json:"nodes"`
		}{Rev: snap.Rev, Node: node, Nodes: snap.Nodes})
	case http.MethodPut, http.MethodPatch:
		var req RelayNodeUpsertRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
			writeRelayJSONError(w, http.StatusBadRequest, "invalid json payload")
			return
		}
		snap, node, err := m.UpdateNode(req)
		if err != nil {
			writeRelayError(w, err)
			return
		}
		_ = json.NewEncoder(w).Encode(struct {
			Rev   int64           `json:"rev"`
			Node  RelayNodeView   `json:"node"`
			Nodes []RelayNodeView `json:"nodes"`
		}{Rev: snap.Rev, Node: node, Nodes: snap.Nodes})
	case http.MethodDelete:
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" && r.Body != nil {
			var body struct {
				ID string `json:"id"`
			}
			_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body)
			id = strings.TrimSpace(body.ID)
		}
		snap, err := m.DeleteNode(id)
		if err != nil {
			writeRelayError(w, err)
			return
		}
		_ = json.NewEncoder(w).Encode(snap)
	default:
		writeRelayJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func writeRelayError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, ErrRelayNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrCannotDeleteOfficial), errors.Is(err, ErrInvalidRelayConfig):
		status = http.StatusBadRequest
	case errors.Is(err, ErrDuplicateRelayURL):
		status = http.StatusConflict
	}
	writeRelayJSONError(w, status, err.Error())
}

func writeRelayJSONError(w http.ResponseWriter, status int, msg string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
