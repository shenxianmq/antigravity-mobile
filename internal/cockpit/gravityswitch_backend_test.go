package cockpit

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func buildTestGravitySwitchXML(t *testing.T, active string, entries []gravitySwitchEntry) []byte {
	t.Helper()
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatalf("marshal entries: %v", err)
	}
	b64 := base64.StdEncoding.EncodeToString(raw)
	xmlStr := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>active</key>
	<string>%s</string>
	<key>mask</key>
	<false/>
	<key>entries</key>
	<data>%s</data>
</dict>
</plist>
`, active, b64)
	return []byte(xmlStr)
}

func TestGravitySwitch_ParseAndGetQuotas(t *testing.T) {
	f73 := 0.734
	f91 := 0.915
	f35 := 0.355
	f100 := 1.0
	f0 := 0.0
	f15 := 0.153
	f88 := 0.889

	// Fixed "now": 2026-12-20T12:30:00Z
	now := time.Date(2026, 12, 20, 12, 30, 0, 0, time.UTC)
	origNow := cockpitNowFunc
	cockpitNowFunc = func() time.Time { return now }
	t.Cleanup(func() { cockpitNowFunc = origNow })

	// Snapshot timestamp: 2026-12-20T12:00:00Z -> CFAbsoluteTime
	snapTime := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cfDate := float64(snapTime.Unix()) - appleReferenceEpochOffsetSec

	entries := []gravitySwitchEntry{
		{
			ID:   "default",
			Note: "Main Pro",
			Snapshot: &gravitySwitchSnapshot{
				Email: "main@example.com",
				Tier:  "PRO",
				Date:  cfDate,
				Buckets: []gravitySwitchBucket{
					{BucketID: "gemini-5h", RemainingFraction: &f73, ResetTime: "2026-12-20T16:53:20Z"},
					{BucketID: "gemini-weekly", RemainingFraction: &f91, ResetTime: "2026-12-26T13:42:46Z"},
					{BucketID: "3p-5h", RemainingFraction: &f100},
					{BucketID: "3p-weekly", RemainingFraction: &f35, ResetTime: "2026-12-24T15:34:40Z"},
				},
			},
		},
		{
			ID: "backup-1",
			Snapshot: &gravitySwitchSnapshot{
				Email: "backup@example.com",
				Tier:  "PRO",
				Date:  cfDate,
				Buckets: []gravitySwitchBucket{
					// Already past resetTime (12:10 < now 12:30) -> should replenish to 100%
					{BucketID: "gemini-5h", RemainingFraction: &f0, ResetTime: "2026-12-20T12:10:00Z"},
					{BucketID: "gemini-weekly", RemainingFraction: &f15, ResetTime: "2026-12-25T00:30:08Z"},
					{BucketID: "3p-5h", RemainingFraction: &f100},
					{BucketID: "3p-weekly", RemainingFraction: &f88, ResetTime: "2026-12-25T00:49:55Z"},
				},
			},
		},
		{
			ID: "team-1",
			Snapshot: &gravitySwitchSnapshot{
				Email:   "admin@team.example.com",
				Tier:    "TEAM STD",
				Date:    cfDate,
				Buckets: []gravitySwitchBucket{},
				Groups: []gravitySwitchQuotaGroup{
					{Name: "Gemini Models", Description: "Your Gemini usage draws from your quota."},
				},
			},
		},
	}

	tmpDir := t.TempDir()
	plistFile := filepath.Join(tmpDir, "com.shenxian.GravitySwitch.plist")
	if err := os.WriteFile(plistFile, buildTestGravitySwitchXML(t, "default", entries), 0o600); err != nil {
		t.Fatalf("write plist: %v", err)
	}
	t.Setenv("GRAVITYSWITCH_PLIST_PATH", plistFile)
	t.Setenv("MGY_ACCOUNT_BACKEND", "gravityswitch")
	InvalidateQuotaCache()
	t.Cleanup(InvalidateQuotaCache)

	backend := ActiveAccountBackend()
	if backend == nil || backend.Kind() != BackendGravitySwitch {
		t.Fatalf("ActiveAccountBackend() = %v, want gravityswitch", backend)
	}

	resp, err := backend.GetQuotas("main@example.com")
	if err != nil {
		t.Fatalf("GetQuotas failed: %v", err)
	}
	if resp.CurrentAccount == nil || resp.CurrentAccount.Email != "main@example.com" {
		t.Fatalf("CurrentAccount = %+v, want main@example.com", resp.CurrentAccount)
	}
	if len(resp.Accounts) != 3 {
		t.Fatalf("len(Accounts) = %d, want 3", len(resp.Accounts))
	}

	mainAcc := resp.Accounts[0]
	if mainAcc.Name != "Main Pro" || mainAcc.SubscriptionTier != "PRO" {
		t.Fatalf("mainAcc meta = %+v", mainAcc)
	}
	if mainAcc.UpdatedAt != snapTime.UnixMilli() {
		t.Fatalf("mainAcc.UpdatedAt = %d, want %d", mainAcc.UpdatedAt, snapTime.UnixMilli())
	}
	if mainAcc.Gemini5h == nil || math.Abs(mainAcc.Gemini5h.RemainingFraction-0.734) > 1e-6 {
		t.Fatalf("mainAcc.Gemini5h = %+v, want 0.734", mainAcc.Gemini5h)
	}
	if mainAcc.ClaudeWeekly == nil || math.Abs(mainAcc.ClaudeWeekly.RemainingFraction-0.355) > 1e-6 {
		t.Fatalf("mainAcc.ClaudeWeekly = %+v, want 0.355", mainAcc.ClaudeWeekly)
	}

	// Backup account's expired 5h bucket should auto-replenish to 100%, weekly stays 15.3%.
	backupAcc := resp.Accounts[1]
	if backupAcc.Gemini5h == nil || backupAcc.Gemini5h.RemainingFraction != 1.0 || backupAcc.Gemini5h.ResetTime != "" {
		t.Fatalf("backupAcc.Gemini5h = %+v, want replenished 1.0", backupAcc.Gemini5h)
	}
	if backupAcc.GeminiWeekly == nil || math.Abs(backupAcc.GeminiWeekly.RemainingFraction-0.153) > 1e-6 {
		t.Fatalf("backupAcc.GeminiWeekly = %+v, want 0.153", backupAcc.GeminiWeekly)
	}

	// Shared TEAM account must not synthesize fake 100% placeholder metrics.
	teamAcc := resp.Accounts[2]
	if teamAcc.SubscriptionTier != "TEAMS" {
		t.Fatalf("teamAcc.SubscriptionTier = %q, want TEAMS", teamAcc.SubscriptionTier)
	}
	if teamAcc.Gemini5h != nil || teamAcc.GeminiWeekly != nil || teamAcc.Claude5h != nil || teamAcc.ClaudeWeekly != nil {
		t.Fatalf("teamAcc shared quota should keep nil buckets, got g5=%+v gw=%+v c5=%+v cw=%+v",
			teamAcc.Gemini5h, teamAcc.GeminiWeekly, teamAcc.Claude5h, teamAcc.ClaudeWeekly)
	}
}
