package cockpit

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"antigravity-mobile/internal/inspector"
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
	if !teamAcc.IsSharedQuota || teamAcc.TierDetail != "TEAM STD" {
		t.Fatalf("teamAcc shared/tier meta = (shared=%v, detail=%q), want (true, TEAM STD)", teamAcc.IsSharedQuota, teamAcc.TierDetail)
	}
	if teamAcc.Gemini5h != nil || teamAcc.GeminiWeekly != nil || teamAcc.Claude5h != nil || teamAcc.ClaudeWeekly != nil {
		t.Fatalf("teamAcc shared quota should keep nil buckets, got g5=%+v gw=%+v c5=%+v cw=%+v",
			teamAcc.Gemini5h, teamAcc.GeminiWeekly, teamAcc.Claude5h, teamAcc.ClaudeWeekly)
	}
}

func TestGravitySwitch_TierDetailAndPlaceholderJSON(t *testing.T) {
	f60 := 0.6
	f80 := 0.8
	disabled := true
	now := time.Date(2026, 12, 29, 3, 0, 0, 0, time.UTC)
	cfDate := float64(now.Unix()) - appleReferenceEpochOffsetSec

	entries := []gravitySwitchEntry{
		{
			ID: "u20",
			Snapshot: &gravitySwitchSnapshot{
				Email: "u20@example.com",
				Tier:  "ULTRA 20X",
				Date:  cfDate,
				Buckets: []gravitySwitchBucket{
					{BucketID: "gemini-5h", RemainingFraction: &f60},
					{BucketID: "gemini-weekly", RemainingFraction: &f80, Disabled: &disabled},
				},
			},
		},
		{
			ID: "u5",
			Snapshot: &gravitySwitchSnapshot{
				Email: "u5@example.com",
				Tier:  "ULTRA 5X",
				Date:  cfDate,
				Buckets: []gravitySwitchBucket{
					{BucketID: "gemini-5h", RemainingFraction: &f80},
				},
			},
		},
	}

	tmpDir := t.TempDir()
	plistFile := filepath.Join(tmpDir, "com.shenxian.GravitySwitch.plist")
	if err := os.WriteFile(plistFile, buildTestGravitySwitchXML(t, "u20", entries), 0o600); err != nil {
		t.Fatalf("write plist: %v", err)
	}
	t.Setenv("GRAVITYSWITCH_PLIST_PATH", plistFile)
	t.Setenv("MGY_ACCOUNT_BACKEND", "gravityswitch")
	InvalidateQuotaCache()
	t.Cleanup(InvalidateQuotaCache)

	resp, err := ActiveAccountBackend().GetQuotas("u20@example.com")
	if err != nil {
		t.Fatalf("GetQuotas failed: %v", err)
	}
	if len(resp.Accounts) != 2 {
		t.Fatalf("len(Accounts) = %d, want 2", len(resp.Accounts))
	}
	u20 := resp.Accounts[0]
	if u20.SubscriptionTier != "ULTRA" || u20.TierDetail != "ULTRA 20X" || u20.IsSharedQuota {
		t.Fatalf("u20 tier meta = (%q, %q, shared=%v)", u20.SubscriptionTier, u20.TierDetail, u20.IsSharedQuota)
	}
	if u20.Gemini5h == nil || u20.Gemini5h.IsPlaceholder {
		t.Fatalf("u20.Gemini5h = %+v, want non-placeholder", u20.Gemini5h)
	}
	if u20.GeminiWeekly == nil || !u20.GeminiWeekly.IsPlaceholder {
		t.Fatalf("u20.GeminiWeekly = %+v, want placeholder for disabled bucket", u20.GeminiWeekly)
	}
	u5 := resp.Accounts[1]
	if u5.TierDetail != "ULTRA 5X" {
		t.Fatalf("u5.TierDetail = %q, want ULTRA 5X", u5.TierDetail)
	}

	raw, err := json.Marshal(u20)
	if err != nil {
		t.Fatalf("marshal u20: %v", err)
	}
	s := string(raw)
	if !strings.Contains(s, `"tier_detail":"ULTRA 20X"`) {
		t.Fatalf("expected tier_detail in json, got %s", s)
	}
	if !strings.Contains(s, `"is_placeholder":true`) {
		t.Fatalf("expected is_placeholder in json for placeholder bucket, got %s", s)
	}
}

func TestGravitySwitch_TopLevelDispatch(t *testing.T) {
	f80 := 0.8
	now := time.Date(2026, 12, 29, 2, 0, 0, 0, time.UTC)
	cfDate := float64(now.Unix()) - appleReferenceEpochOffsetSec

	entries := []gravitySwitchEntry{
		{
			ID: "gs-main",
			Snapshot: &gravitySwitchSnapshot{
				Email: "gs-main@example.com",
				Tier:  "PRO",
				Date:  cfDate,
				Buckets: []gravitySwitchBucket{
					{BucketID: "gemini-5h", RemainingFraction: &f80},
				},
			},
		},
		{
			ID: "gs-backup",
			Snapshot: &gravitySwitchSnapshot{
				Email: "gs-backup@example.com",
				Tier:  "PRO",
				Date:  cfDate,
				Buckets: []gravitySwitchBucket{
					{BucketID: "gemini-5h", RemainingFraction: &f80},
				},
			},
		},
	}

	tmpDir := t.TempDir()
	plistFile := filepath.Join(tmpDir, "com.shenxian.GravitySwitch.plist")
	if err := os.WriteFile(plistFile, buildTestGravitySwitchXML(t, "gs-main", entries), 0o600); err != nil {
		t.Fatalf("write plist: %v", err)
	}
	emptyProfilesDir := filepath.Join(tmpDir, "empty-profiles")
	if err := os.MkdirAll(emptyProfilesDir, 0o700); err != nil {
		t.Fatalf("mkdir profiles: %v", err)
	}

	// Point COCKPIT_DATA_DIR to a non-existent dir while GRAVITYSWITCH_PLIST_PATH is explicitly set,
	// so auto mode deterministically activates GravitySwitch and any accidental Cockpit fallback fails loudly.
	t.Setenv("MGY_ACCOUNT_BACKEND", "auto")
	t.Setenv("GRAVITYSWITCH_PLIST_PATH", plistFile)
	t.Setenv("GRAVITYSWITCH_PROFILES_DIR", emptyProfilesDir)
	t.Setenv("COCKPIT_DATA_DIR", filepath.Join(tmpDir, "nonexistent-cockpit"))
	InvalidateQuotaCache()
	t.Cleanup(InvalidateQuotaCache)

	if got := ActiveAccountBackendKind(); got != BackendGravitySwitch {
		t.Fatalf("ActiveAccountBackendKind() = %q, want %q", got, BackendGravitySwitch)
	}

	// 1. Top-level GetQuotas must dispatch to GravitySwitch.
	quotas, err := GetQuotas("gs-main@example.com")
	if err != nil {
		t.Fatalf("GetQuotas() error = %v", err)
	}
	if len(quotas.Accounts) != 2 || quotas.Accounts[0].Email != "gs-main@example.com" {
		t.Fatalf("GetQuotas() unexpected accounts: %+v", quotas.Accounts)
	}

	// 2. Top-level RefreshBackupQuotas must dispatch to GravitySwitch (never Cockpit WS).
	refreshed, outcome := RefreshBackupQuotas(RefreshModeManual, "gs-main@example.com")
	if outcome.Status != RefreshStatusRefreshed || refreshed == nil || len(refreshed.Accounts) != 2 {
		t.Fatalf("RefreshBackupQuotas() = (%+v, %+v), want refreshed with 2 accounts", refreshed, outcome)
	}

	// 3. EnsureCockpitAntigravityConfig must be a no-op under GravitySwitch.
	if err := EnsureCockpitAntigravityConfig(); err != nil {
		t.Fatalf("EnsureCockpitAntigravityConfig() error = %v, want nil", err)
	}

	// 4. Top-level SwitchAccount must dispatch to switchAccountViaGravitySwitch:
	//    - Missing profile token for a known GravitySwitch entry returns ErrSwitchOAuthUnavailable (not Cockpit WS error).
	//    - Unknown account ID returns ACCOUNT_NOT_FOUND from GravitySwitch lookup.
	if err := SwitchAccount("gs-backup"); !errors.Is(err, ErrSwitchOAuthUnavailable) {
		t.Fatalf("SwitchAccount(gs-backup) err = %v, want ErrSwitchOAuthUnavailable", err)
	}
	if err := SwitchAccount("gs-missing"); err == nil || !strings.Contains(err.Error(), "ACCOUNT_NOT_FOUND") {
		t.Fatalf("SwitchAccount(gs-missing) err = %v, want ACCOUNT_NOT_FOUND", err)
	}

	t.Run("no GUI blocks switch before quit", func(t *testing.T) {
		writeTestGravitySwitchSession(t, emptyProfilesDir, "gs-backup", "refresh-backup-token")
		origPre, origQuit := preSwitchLaunchCheckFn, quitAntigravityBeforeSwitch
		t.Cleanup(func() { preSwitchLaunchCheckFn, quitAntigravityBeforeSwitch = origPre, origQuit })
		preSwitchLaunchCheckFn = func() error { return inspector.ErrDesktopGUISessionUnavailable }
		quitAntigravityBeforeSwitch = func() error { return errors.New("unexpected quit before pre-flight") }
		if err := SwitchAccount("gs-backup"); !errors.Is(err, inspector.ErrDesktopGUISessionUnavailable) {
			t.Fatalf("SwitchAccount(gs-backup) err = %v, want ErrDesktopGUISessionUnavailable", err)
		}
	})
}

func writeTestGravitySwitchSession(t *testing.T, profilesDir, profileID, refreshToken string) {
	t.Helper()
	sessionPath := filepath.Join(profilesDir, profileID, "home", ".gemini", "antigravity-cli", "antigravity-oauth-token-unified")
	if err := os.MkdirAll(filepath.Dir(sessionPath), 0o700); err != nil {
		t.Fatalf("mkdir session dir: %v", err)
	}
	payload := fmt.Sprintf(`{"token":{"refresh_token":%q}}`, refreshToken)
	if err := os.WriteFile(sessionPath, []byte(payload), 0o600); err != nil {
		t.Fatalf("write session file: %v", err)
	}
}

func TestGravitySwitch_SwitchRollbackOnVerificationMismatch(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	profilesDir := filepath.Join(tmpDir, "profiles")
	writeTestGravitySwitchSession(t, profilesDir, "gs-orig", "refresh-orig-token")
	writeTestGravitySwitchSession(t, profilesDir, "gs-target", "refresh-target-token")

	entries := []gravitySwitchEntry{
		{ID: "gs-orig", Snapshot: &gravitySwitchSnapshot{Email: "orig@example.com", Tier: "PRO"}},
		{ID: "gs-target", Snapshot: &gravitySwitchSnapshot{Email: "target@example.com", Tier: "PRO"}},
	}
	plistFile := filepath.Join(tmpDir, "com.shenxian.GravitySwitch.plist")
	if err := os.WriteFile(plistFile, buildTestGravitySwitchXML(t, "gs-orig", entries), 0o600); err != nil {
		t.Fatalf("write plist: %v", err)
	}

	t.Setenv("MGY_ACCOUNT_BACKEND", "gravityswitch")
	t.Setenv("GRAVITYSWITCH_PLIST_PATH", plistFile)
	t.Setenv("GRAVITYSWITCH_PROFILES_DIR", profilesDir)

	origQuit := quitAntigravityBeforeSwitch
	origLaunch := launchAntigravityFn
	origWait := waitLiveUserEmailFn
	origWriteKeychain := gravitySwitchWriteKeychainFn
	origWriteActive := gravitySwitchWriteActiveFn
	origDelay := relaunchSettleDelay
	t.Cleanup(func() {
		quitAntigravityBeforeSwitch = origQuit
		launchAntigravityFn = origLaunch
		waitLiveUserEmailFn = origWait
		gravitySwitchWriteKeychainFn = origWriteKeychain
		gravitySwitchWriteActiveFn = origWriteActive
		relaunchSettleDelay = origDelay
	})

	relaunchSettleDelay = 0
	quitCount := 0
	launchCount := 0
	waitCount := 0
	var writtenSecrets []string
	var writtenActiveIDs []string

	quitAntigravityBeforeSwitch = func() error { quitCount++; return nil }
	launchAntigravityFn = func() error { launchCount++; return nil }
	gravitySwitchWriteKeychainFn = func(_, _, secret string) error {
		writtenSecrets = append(writtenSecrets, secret)
		return nil
	}
	gravitySwitchWriteActiveFn = func(id string) error {
		writtenActiveIDs = append(writtenActiveIDs, id)
		return nil
	}
	waitLiveUserEmailFn = func(time.Duration) (string, error) {
		waitCount++
		if waitCount == 1 {
			return "wrong@example.com", nil // triggers rollback
		}
		return "orig@example.com", nil // rollback verification succeeds
	}

	err := SwitchAccount("gs-target")
	if !errors.Is(err, ErrSwitchVerificationMismatch) {
		t.Fatalf("SwitchAccount err = %v, want ErrSwitchVerificationMismatch", err)
	}
	if quitCount != 2 || launchCount != 2 {
		t.Fatalf("quitCount=%d launchCount=%d, want 2 and 2 (switch + rollback)", quitCount, launchCount)
	}
	if len(writtenActiveIDs) != 2 || writtenActiveIDs[0] != "gs-target" || writtenActiveIDs[1] != "gs-orig" {
		t.Fatalf("writtenActiveIDs = %v, want [gs-target gs-orig]", writtenActiveIDs)
	}
	if len(writtenSecrets) != 2 || writtenSecrets[0] == writtenSecrets[1] {
		t.Fatalf("expected 2 distinct keychain writes (target then orig), got %d", len(writtenSecrets))
	}
	decodedOrig, decErr := base64.StdEncoding.DecodeString(strings.TrimPrefix(writtenSecrets[1], "go-keyring-base64:"))
	if decErr != nil || !strings.Contains(string(decodedOrig), "refresh-orig-token") {
		t.Fatalf("rollback secret did not restore original token: %q (err=%v)", string(decodedOrig), decErr)
	}
}

func TestGravitySwitch_SwitchReopensAppOnKeychainWriteFailure(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	profilesDir := filepath.Join(tmpDir, "profiles")
	writeTestGravitySwitchSession(t, profilesDir, "gs-target", "refresh-target-token")

	entries := []gravitySwitchEntry{
		{ID: "gs-target", Snapshot: &gravitySwitchSnapshot{Email: "target@example.com", Tier: "PRO"}},
	}
	plistFile := filepath.Join(tmpDir, "com.shenxian.GravitySwitch.plist")
	if err := os.WriteFile(plistFile, buildTestGravitySwitchXML(t, "gs-target", entries), 0o600); err != nil {
		t.Fatalf("write plist: %v", err)
	}

	t.Setenv("MGY_ACCOUNT_BACKEND", "gravityswitch")
	t.Setenv("GRAVITYSWITCH_PLIST_PATH", plistFile)
	t.Setenv("GRAVITYSWITCH_PROFILES_DIR", profilesDir)

	origQuit := quitAntigravityBeforeSwitch
	origLaunch := launchAntigravityFn
	origWriteKeychain := gravitySwitchWriteKeychainFn
	origDelay := relaunchSettleDelay
	t.Cleanup(func() {
		quitAntigravityBeforeSwitch = origQuit
		launchAntigravityFn = origLaunch
		gravitySwitchWriteKeychainFn = origWriteKeychain
		relaunchSettleDelay = origDelay
	})

	relaunchSettleDelay = 0
	launchCount := 0
	quitAntigravityBeforeSwitch = func() error { return nil }
	launchAntigravityFn = func() error { launchCount++; return nil }
	gravitySwitchWriteKeychainFn = func(_, _, _ string) error {
		return errors.New("simulated keychain lock")
	}

	err := SwitchAccount("gs-target")
	if !errors.Is(err, ErrSwitchKeychainWriteFailed) {
		t.Fatalf("SwitchAccount err = %v, want ErrSwitchKeychainWriteFailed", err)
	}
	if launchCount != 1 {
		t.Fatalf("launchCount = %d, want 1 (must reopen Antigravity after write failure)", launchCount)
	}
}
