package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"antigravity-mobile/internal/auth"
	"antigravity-mobile/internal/config"
	"antigravity-mobile/internal/relay"
	"antigravity-mobile/internal/tunnel"
)

type officialRelayRunnerHandle struct {
	mu        sync.Mutex
	cancel    context.CancelFunc
	primary   tunnel.Provider
	secondary tunnel.Provider
}

func (h *officialRelayRunnerHandle) Stop() {
	h.mu.Lock()
	cancel := h.cancel
	p := h.primary
	s := h.secondary
	h.primary = nil
	h.secondary = nil
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if p != nil {
		p.Stop()
	}
	if s != nil {
		s.Stop()
	}
}

func startOfficialRelayRunner(
	parentCtx context.Context,
	cfgCopy config.CloudflareConfig,
	relayListener *relay.StreamListener,
	localWSAddrFn func() string,
	authStore *auth.AuthStore,
	authHandler *auth.AuthHandler,
	cb tunnel.OfficialRelayCallbacks,
) *officialRelayRunnerHandle {
	ctx, cancel := context.WithCancel(parentCtx)
	h := &officialRelayRunnerHandle{cancel: cancel}

	go func() {
		var fallbackOnce sync.Once
		report := func(status, pubURL, sub, nodeID, lastErr string) {
			if cb.OnStatus != nil {
				cb.OnStatus(status, pubURL, sub, nodeID, lastErr)
			}
		}

		localAddr := "127.0.0.1:58900"
		if localWSAddrFn != nil {
			if a := strings.TrimSpace(localWSAddrFn()); a != "" {
				localAddr = a
			}
		}

		makeRelayOpts := func() tunnel.ProviderOptions {
			return tunnel.ProviderOptions{
				RelayListener: relayListener,
				LocalAddr:     localAddr,
				RefreshFunc: func(rctx context.Context) ([]relay.NodeConfig, error) {
					if cfgCopy.WorkerURL == "" {
						return nil, fmt.Errorf("worker url empty")
					}
					fresh, err := tunnel.RegisterOrFetchTunnelWithOptions(rctx, cfgCopy.WorkerURL, cfgCopy.InviteCode, tunnel.RegisterOptions{
						ClientVersion: Version,
						Capabilities:  []string{tunnel.ModeRelayV1},
						SkipCache:     true,
					})
					if err != nil {
						return nil, err
					}
					if len(fresh.RelayNodes) > 0 {
						if cfgCopy.Token == "" {
							_ = tunnel.UpdateCachedRelayPool(nil, fresh.RelayNodes, nil)
						}
						return fresh.RelayNodes, nil
					}
					if fresh.RelayEndpoint != "" && fresh.Token != "" && fresh.URL != "" {
						healthURL := strings.Replace(fresh.RelayEndpoint, "wss://", "https://", 1)
						healthURL = strings.Replace(healthURL, "ws://", "http://", 1)
						healthURL = strings.Replace(healthURL, "/_mgy_tunnel", "/healthz", 1)
						single := []relay.NodeConfig{{
							ID: "default", Region: fresh.Region, Priority: 10,
							Endpoint: fresh.RelayEndpoint, HealthURL: healthURL,
							Subdomain: fresh.Subdomain, URL: fresh.URL, Token: fresh.Token,
						}}
						if cfgCopy.Token == "" {
							_ = tunnel.UpdateCachedRelayPool(nil, single, nil)
						}
						return single, nil
					}
					return nil, fmt.Errorf("no relay nodes returned")
				},
				OnEndpointChanged: func(node relay.NodeConfig) {
					if cfgCopy.Token == "" {
						_ = tunnel.UpdateCachedRelayPool(&node, nil, nil)
					}
					report(tunnel.RelayStatusConnected, node.URL, node.Subdomain, node.ID, "")
				},
				OnConnected: func(node relay.NodeConfig) {
					if cfgCopy.Token == "" {
						_ = tunnel.UpdateCachedRelayPool(&node, nil, nil)
					}
					if portalURL := tunnel.OfficialRelayPortalURL(cfgCopy.WorkerURL, node.Subdomain); portalURL != "" {
						slog.Info("🌐 [RelayPool] 官方 E2EE 专属多池已连接", "node", node.ID, "portal_url", portalURL)
					}
					report(tunnel.RelayStatusConnected, node.URL, node.Subdomain, node.ID, "")
				},
				OnAllFailed: func() {
					report(tunnel.RelayStatusError, "", "", "", "official relay nodes unreachable, retrying")
					allowCFFallback := strings.EqualFold(strings.TrimSpace(os.Getenv("MGY_ALLOW_CF_FALLBACK")), "1") ||
						strings.EqualFold(strings.TrimSpace(os.Getenv("MGY_ALLOW_CF_FALLBACK")), "true")
					if !allowCFFallback || cfgCopy.Token != "" || cfgCopy.WorkerURL == "" {
						slog.Warn("⚠️  [RelayPool] 官方中继节点暂时不可达，将持续自动退避重连 E2EE 节点池")
						return
					}
					fallbackOnce.Do(func() {
						fbRes, fbErr := tunnel.RegisterOrFetchTunnelWithOptions(ctx, cfgCopy.WorkerURL, cfgCopy.InviteCode, tunnel.RegisterOptions{
							ClientVersion: Version,
							Capabilities:  []string{tunnel.ModeCloudflare},
							SkipCache:     true,
						})
						if fbErr != nil || fbRes == nil || ctx.Err() != nil {
							return
						}
						fbProv, pErr := tunnel.NewProvider(ctx, fbRes, &cfgCopy)
						if pErr != nil || fbProv.Start(ctx) != nil {
							return
						}
						h.mu.Lock()
						if ctx.Err() != nil {
							h.mu.Unlock()
							fbProv.Stop()
							return
						}
						if h.secondary != nil {
							h.secondary.Stop()
						}
						h.secondary = fbProv
						h.mu.Unlock()
						report(tunnel.RelayStatusConnected, fbProv.PublicURL(), fbProv.Subdomain(), "cf-fallback", "")
					})
				},
			}
		}

		var cfRes *tunnel.CFTunnelResult
		if cfgCopy.Token != "" {
			cfRes = &tunnel.CFTunnelResult{
				Success:   true,
				Mode:      tunnel.ModeCloudflare,
				Token:     cfgCopy.Token,
				Subdomain: "custom.mgy",
				URL:       "https://custom.mgy",
			}
		} else {
			cached := tunnel.LoadCachedTunnelResult()
			if cached != nil && cached.EffectiveMode() == tunnel.ModeRelayV1 {
				cfRes = cached
				if cfgCopy.WorkerURL != "" {
					refreshCtx, cancelRefresh := context.WithTimeout(ctx, 6*time.Second)
					freshRes, rErr := tunnel.RegisterOrFetchTunnelWithOptions(refreshCtx, cfgCopy.WorkerURL, cfgCopy.InviteCode, tunnel.RegisterOptions{
						ClientVersion: Version,
						Capabilities:  []string{tunnel.ModeRelayV1},
						SkipCache:     true,
					})
					cancelRefresh()
					if rErr == nil && freshRes != nil && freshRes.EffectiveMode() == tunnel.ModeRelayV1 {
						cfRes = freshRes
					}
				}
			} else {
				var err error
				cfRes, err = tunnel.RegisterOrFetchTunnelWithOptions(ctx, cfgCopy.WorkerURL, cfgCopy.InviteCode, tunnel.RegisterOptions{
					ClientVersion: Version,
					Capabilities:  []string{tunnel.ModeRelayV1},
					SkipCache:     true,
				})
				if err != nil {
					if ctx.Err() == nil {
						slog.Warn("⚠️  [RelayPool] 官方中继注册失败", "err", err)
						report(tunnel.RelayStatusError, "", "", "", err.Error())
					}
					return
				}
			}
		}

		if cfRes == nil || ctx.Err() != nil {
			return
		}
		prov, err := tunnel.NewProviderWithOptions(ctx, cfRes, &cfgCopy, makeRelayOpts())
		if err != nil {
			if ctx.Err() == nil {
				report(tunnel.RelayStatusError, "", "", "", err.Error())
			}
			return
		}
		if err := prov.Start(ctx); err != nil {
			if ctx.Err() == nil {
				report(tunnel.RelayStatusError, "", "", "", err.Error())
			}
			return
		}
		h.mu.Lock()
		if ctx.Err() != nil {
			h.mu.Unlock()
			prov.Stop()
			return
		}
		h.primary = prov
		h.mu.Unlock()

		if poolProv, ok := prov.(*relay.PoolProvider); ok && cfgCopy.Token == "" {
			activeNode := poolProv.ActiveNode()
			_ = tunnel.UpdateCachedRelayPool(&activeNode, cfRes.RelayNodes, cfRes)
		}
		if prov.PublicURL() != "" {
			report(tunnel.RelayStatusConnecting, prov.PublicURL(), prov.Subdomain(), "", "")
		}
		_ = authStore
		_ = authHandler
	}()

	return h
}
