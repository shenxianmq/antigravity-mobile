package cockpit

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"antigravity-mobile/internal/config"
	"antigravity-mobile/internal/logx"
	"antigravity-mobile/internal/procutil"
)

const (
	// GravitySwitchInstallHint is shown when MGY_ACCOUNT_BACKEND=gravityswitch is configured
	// but no GravitySwitch account data is detected.
	GravitySwitchInstallHint = "当前已配置 MGY_ACCOUNT_BACKEND=gravityswitch，但未检测到 GravitySwitch 多账号数据（com.shenxian.GravitySwitch），请先打开 GravitySwitch 并刷新账号额度"

	gravitySwitchDomain       = "com.shenxian.GravitySwitch"
	gravitySwitchPlistRelPath = "Library/Preferences/com.shenxian.GravitySwitch.plist"
	gravitySwitchCacheTTL     = 10 * time.Second
	gravitySwitchCmdTimeout   = 5 * time.Second
	// Apple CFAbsoluteTime epoch is 2001-01-01T00:00:00Z (978307200 seconds after Unix epoch).
	appleReferenceEpochOffsetSec = 978307200.0
)

// ErrSwitchGravitySwitchUnavailable is returned when GravitySwitch account storage or credentials are missing.
var ErrSwitchGravitySwitchUnavailable = errors.New("gravityswitch account storage unavailable")

type gravitySwitchBucket struct {
	BucketID          string   `json:"bucketId"`
	RemainingFraction *float64 `json:"remainingFraction"`
	Disabled          *bool    `json:"disabled"`
	ResetTime         string   `json:"resetTime"`
}

type gravitySwitchQuotaGroup struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type gravitySwitchSnapshot struct {
	Email   string                    `json:"email"`
	Tier    string                    `json:"tier"`
	Buckets []gravitySwitchBucket     `json:"buckets"`
	Groups  []gravitySwitchQuotaGroup `json:"groups"`
	Date    float64                   `json:"date"`
}

func (s *gravitySwitchSnapshot) isSharedQuota() bool {
	if s == nil || len(s.Buckets) > 0 {
		return false
	}
	if len(s.Groups) > 0 {
		return true
	}
	upper := strings.ToUpper(strings.TrimSpace(s.Tier))
	return strings.Contains(upper, "TEAM") ||
		strings.Contains(upper, "WORKSPACE") ||
		strings.Contains(upper, "ENTERPRISE") ||
		strings.Contains(upper, "PAYG")
}

func (s *gravitySwitchSnapshot) updatedAtMs() int64 {
	if s == nil || s.Date <= 0 || math.IsNaN(s.Date) || math.IsInf(s.Date, 0) {
		return 0
	}
	return int64(math.Round((s.Date + appleReferenceEpochOffsetSec) * 1000.0))
}

type gravitySwitchEntry struct {
	ID       string                 `json:"id"`
	Snapshot *gravitySwitchSnapshot `json:"snapshot"`
	Note     string                 `json:"note"`
	Included *bool                  `json:"included"`
}

func (e gravitySwitchEntry) normalizedEmail() string {
	if e.Snapshot == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(e.Snapshot.Email))
}

type gravitySwitchState struct {
	ActiveID string
	Entries  []gravitySwitchEntry
}

// gravitySwitchLoadXMLFn is a test seam for reading GravitySwitch preferences as XML plist bytes.
var gravitySwitchLoadXMLFn = loadGravitySwitchPlistXML

// gravitySwitchWriteActiveFn is a test seam for updating GravitySwitch's active account ID.
var gravitySwitchWriteActiveFn = writeGravitySwitchActiveID

// gravitySwitchWriteKeychainFn is a test seam for writing GravitySwitch's unified Keychain entry.
var gravitySwitchWriteKeychainFn = writeMacKeychainGenericPassword

type gravitySwitchAccountBackend struct{}

func (gravitySwitchAccountBackend) Kind() AccountBackendKind { return BackendGravitySwitch }
func (gravitySwitchAccountBackend) DisplayName() string      { return "GravitySwitch" }
func (gravitySwitchAccountBackend) IsAvailable() bool        { return isGravitySwitchInstalled() }

func (gravitySwitchAccountBackend) CurrentAccountEmailHint() string {
	state, err := loadGravitySwitchState()
	if err != nil || state == nil || state.ActiveID == "" {
		return ""
	}
	for _, entry := range state.Entries {
		if entry.ID == state.ActiveID {
			return entry.normalizedEmail()
		}
	}
	return ""
}

func (gravitySwitchAccountBackend) ResolveAccountEmail(accountID string) string {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return ""
	}
	if strings.Contains(accountID, "@") {
		return strings.ToLower(accountID)
	}
	state, err := loadGravitySwitchState()
	if err != nil || state == nil {
		return ""
	}
	for _, entry := range state.Entries {
		if strings.EqualFold(entry.ID, accountID) {
			return entry.normalizedEmail()
		}
	}
	return ""
}

func (gravitySwitchAccountBackend) GetQuotas(activeEmails ...string) (*CockpitQuotaResponse, error) {
	return getGravitySwitchQuotas(activeEmails...)
}

func (gravitySwitchAccountBackend) RefreshBackups(_ RefreshMode, activeEmails ...string) (*CockpitQuotaResponse, RefreshOutcome) {
	if config.StrictAntigravityDataDirEnabled() {
		return nil, RefreshOutcome{Status: RefreshStatusNoBackups}
	}
	InvalidateQuotaCache()
	quotas, err := getGravitySwitchQuotas(activeEmails...)
	if err != nil {
		return nil, RefreshOutcome{Status: RefreshStatusCockpitOffline, Err: err}
	}
	if quotas == nil || len(quotas.Accounts) <= 1 {
		return quotas, RefreshOutcome{Status: RefreshStatusNoBackups}
	}
	return quotas, RefreshOutcome{Status: RefreshStatusRefreshed}
}

func (gravitySwitchAccountBackend) SwitchAccount(accountID string) error {
	return switchAccountViaGravitySwitch(accountID)
}

// GetGravitySwitchPlistPath resolves the GravitySwitch preferences plist path.
// Supports GRAVITYSWITCH_PLIST_PATH override (set to "none"/"off"/"0" to disable).
func GetGravitySwitchPlistPath() (string, bool) {
	if override, ok := os.LookupEnv("GRAVITYSWITCH_PLIST_PATH"); ok {
		trimmed := strings.TrimSpace(override)
		lower := strings.ToLower(trimmed)
		if trimmed == "" || lower == "none" || lower == "off" || lower == "0" || lower == "false" {
			return "", false
		}
		return filepath.Clean(trimmed), true
	}
	if runtime.GOOS != "darwin" {
		return "", false
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", false
	}
	return filepath.Join(home, gravitySwitchPlistRelPath), true
}

func getGravitySwitchProfilesDir() (string, error) {
	if override := strings.TrimSpace(os.Getenv("GRAVITYSWITCH_PROFILES_DIR")); override != "" {
		return filepath.Clean(override), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", errors.New("cannot resolve user home directory")
	}
	return filepath.Join(home, "Library", "Application Support", "GravitySwitch", "Profiles"), nil
}

func runGravitySwitchCmd(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gravitySwitchCmdTimeout)
	defer cancel()
	cmd := procutil.HideWindow(exec.CommandContext(ctx, name, args...))
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			return nil, fmt.Errorf("%s %s: %w (%s)", name, strings.Join(args, " "), err, errMsg)
		}
		return nil, fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}

func loadGravitySwitchPlistXML() ([]byte, error) {
	plistPath, enabled := GetGravitySwitchPlistPath()
	if !enabled {
		return nil, os.ErrNotExist
	}
	fi, err := os.Stat(plistPath)
	if err != nil {
		return nil, err
	}
	if fi.IsDir() {
		return nil, fmt.Errorf("gravityswitch plist path is a directory: %s", plistPath)
	}

	// When using the default macOS preferences location, read via `defaults export` so cfprefsd's
	// latest in-memory writes from GravitySwitch are reflected immediately without waiting for flush.
	if strings.TrimSpace(os.Getenv("GRAVITYSWITCH_PLIST_PATH")) == "" && runtime.GOOS == "darwin" {
		if xmlBytes, err := runGravitySwitchCmd("/usr/bin/defaults", "export", gravitySwitchDomain, "-"); err == nil && len(bytes.TrimSpace(xmlBytes)) > 0 {
			return xmlBytes, nil
		}
	}

	raw, err := os.ReadFile(plistPath)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.HasPrefix(trimmed, []byte("<?xml")) || bytes.HasPrefix(trimmed, []byte("<plist")) {
		return raw, nil
	}
	if runtime.GOOS == "darwin" {
		return runGravitySwitchCmd("/usr/bin/plutil", "-convert", "xml1", "-o", "-", plistPath)
	}
	return nil, errors.New("unsupported binary plist format on non-darwin platform")
}

func parseGravitySwitchPlistXML(xmlBytes []byte) (*gravitySwitchState, error) {
	dec := xml.NewDecoder(bytes.NewReader(xmlBytes))
	var (
		inTopDict  bool
		dictDepth  int
		currentKey string
		activeID   string
		entriesRaw []byte
	)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode gravityswitch plist xml: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "dict":
				dictDepth++
				if dictDepth == 1 {
					inTopDict = true
				}
			case "key":
				if inTopDict && dictDepth == 1 {
					var k string
					if err := dec.DecodeElement(&k, &t); err != nil {
						return nil, err
					}
					currentKey = strings.TrimSpace(k)
				}
			case "string":
				if inTopDict && dictDepth == 1 && currentKey != "" {
					var v string
					if err := dec.DecodeElement(&v, &t); err != nil {
						return nil, err
					}
					if currentKey == "active" {
						activeID = strings.TrimSpace(v)
					}
					currentKey = ""
				}
			case "data":
				if inTopDict && dictDepth == 1 && currentKey != "" {
					var b64 string
					if err := dec.DecodeElement(&b64, &t); err != nil {
						return nil, err
					}
					if currentKey == "entries" {
						cleaned := strings.Map(func(r rune) rune {
							if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
								return -1
							}
							return r
						}, b64)
						decoded, decErr := base64.StdEncoding.DecodeString(cleaned)
						if decErr != nil {
							return nil, fmt.Errorf("decode gravityswitch entries base64: %w", decErr)
						}
						entriesRaw = decoded
					}
					currentKey = ""
				}
			default:
				if inTopDict && dictDepth == 1 && currentKey != "" {
					if err := dec.Skip(); err != nil {
						return nil, err
					}
					currentKey = ""
				}
			}
		case xml.EndElement:
			if t.Name.Local == "dict" && dictDepth > 0 {
				dictDepth--
				if dictDepth == 0 {
					inTopDict = false
				}
			}
		}
	}

	if len(entriesRaw) == 0 {
		return &gravitySwitchState{ActiveID: activeID}, nil
	}
	var entries []gravitySwitchEntry
	if err := json.Unmarshal(entriesRaw, &entries); err != nil {
		return nil, fmt.Errorf("parse gravityswitch entries json: %w", err)
	}
	return &gravitySwitchState{
		ActiveID: activeID,
		Entries:  entries,
	}, nil
}

func loadGravitySwitchState() (*gravitySwitchState, error) {
	xmlBytes, err := gravitySwitchLoadXMLFn()
	if err != nil {
		return nil, err
	}
	return parseGravitySwitchPlistXML(xmlBytes)
}

func isGravitySwitchInstalled() bool {
	state, err := loadGravitySwitchState()
	if err != nil || state == nil {
		return false
	}
	for _, entry := range state.Entries {
		if entry.normalizedEmail() != "" {
			return true
		}
	}
	return false
}

func parseGravitySwitchEntrySnapshot(entry gravitySwitchEntry, isCurrent bool, isFree bool, nowMs int64) parsedQuotaSnapshot {
	var snap parsedQuotaSnapshot
	if entry.Snapshot == nil {
		return snap
	}
	obsMs := entry.Snapshot.updatedAtMs()
	if obsMs > 0 {
		snap.updatedAt = time.UnixMilli(obsMs)
		snap.updatedAtMs = obsMs
	}

	for _, b := range entry.Snapshot.Buckets {
		if b.Disabled != nil && *b.Disabled {
			continue
		}
		if b.RemainingFraction == nil {
			continue
		}
		frac := *b.RemainingFraction
		if frac < 0 {
			frac = 0
		} else if frac > 1 {
			frac = 1
		}

		resetISO := strings.TrimSpace(b.ResetTime)
		if resetISO != "" {
			if resetTime, err := time.Parse(time.RFC3339Nano, resetISO); err == nil {
				resetMs := resetTime.UnixMilli()
				snapshotAfterReset := obsMs > 0 && obsMs >= resetMs
				if !isCurrent && !snapshotAfterReset && nowMs >= resetMs && frac < 1.0 {
					// Expired backup window has replenished.
					frac = 1.0
					resetISO = ""
				} else {
					resetISO = resetTime.UTC().Format(time.RFC3339)
				}
			}
		}

		switch classifyQuotaBucket(b.BucketID, "", "") {
		case bucketGemini5h:
			if !isFree {
				snap.gemini5h = makeMetric(&frac, resetISO)
				snap.hasAnyQuotaData = true
			}
		case bucketGeminiWeekly:
			snap.geminiWeekly = makeMetric(&frac, resetISO)
			snap.hasAnyQuotaData = true
		case bucketClaude5h:
			if !isFree {
				snap.claude5h = makeMetric(&frac, resetISO)
				snap.hasAnyQuotaData = true
			}
		case bucketClaudeWeekly:
			snap.claudeWeekly = makeMetric(&frac, resetISO)
			snap.hasAnyQuotaData = true
		default:
			if snap.gemini4Argon == nil && isArgonModelOrBucket(b.BucketID) {
				snap.gemini4Argon = makeMetric(&frac, resetISO)
				snap.hasDedicatedArgonBucket = true
				snap.hasAnyQuotaData = true
			}
		}
	}

	finalizeParsedQuotaSnapshot(&snap)
	return snap
}

func getGravitySwitchQuotas(activeEmails ...string) (*CockpitQuotaResponse, error) {
	emailKey := ""
	if len(activeEmails) > 0 {
		emailKey = strings.ToLower(strings.TrimSpace(activeEmails[0]))
	}
	cacheKey := "gravityswitch:" + emailKey

	startEpoch := CurrentAccountEpoch()
	quotaCacheMu.RLock()
	if entry := quotaCacheByEmail[cacheKey]; entry != nil && entry.epoch == startEpoch && time.Now().Before(entry.expiresAt) {
		cached := entry.data
		quotaCacheMu.RUnlock()
		return cached, nil
	}
	quotaCacheMu.RUnlock()

	state, err := loadGravitySwitchState()
	if err != nil {
		if os.IsNotExist(err) {
			emptyResp := &CockpitQuotaResponse{
				Accounts:     []AccountQuota{},
				UpdatedAt:    time.Now().UnixMilli(),
				AccountEpoch: startEpoch,
			}
			writeQuotaCacheIfEpoch(cacheKey, startEpoch, emptyResp, gravitySwitchCacheTTL)
			return emptyResp, nil
		}
		return nil, err
	}

	resolvedCurrentID := ""
	if emailKey != "" {
		for _, entry := range state.Entries {
			if strings.EqualFold(entry.normalizedEmail(), emailKey) {
				resolvedCurrentID = entry.ID
				break
			}
		}
	}
	if resolvedCurrentID == "" && state.ActiveID != "" {
		for _, entry := range state.Entries {
			if entry.ID == state.ActiveID && entry.normalizedEmail() != "" {
				resolvedCurrentID = entry.ID
				break
			}
		}
	}

	nowMs := cockpitNowFunc().UnixMilli()
	var accountsList []AccountQuota
	var currentAcc *AccountQuota
	maxUpdatedAt := int64(0)

	for _, entry := range state.Entries {
		email := entry.normalizedEmail()
		if email == "" || entry.Snapshot == nil {
			continue
		}
		isCurrent := entry.ID == resolvedCurrentID
		rawTier := strings.TrimSpace(entry.Snapshot.Tier)
		tier := normalizeSubscriptionTier(rawTier)
		isFree := tier == "FREE"
		isShared := entry.Snapshot.isSharedQuota()

		item := AccountQuota{
			ID:               entry.ID,
			Email:            email,
			Name:             strings.TrimSpace(entry.Note),
			SubscriptionTier: tier,
			TierDetail:       rawTier,
			IsSharedQuota:    isShared,
			IsCurrent:        isCurrent,
		}

		snap := parseGravitySwitchEntrySnapshot(entry, isCurrent, isFree, nowMs)
		item.UpdatedAt = snap.updatedAtMs
		item.Gemini5h = snap.gemini5h
		item.GeminiWeekly = snap.geminiWeekly
		item.Claude5h = snap.claude5h
		item.ClaudeWeekly = snap.claudeWeekly
		item.Gemini4Argon = snap.gemini4Argon

		if item.UpdatedAt > maxUpdatedAt {
			maxUpdatedAt = item.UpdatedAt
		}

		if isFree {
			item.Claude5h = nil
			item.Gemini5h = nil
		} else if !isShared {
			if item.Gemini5h == nil {
				item.Gemini5h = placeholderReadyMetric()
			}
			if item.Claude5h == nil {
				item.Claude5h = placeholderReadyMetric()
			}
		}
		if !isShared {
			if item.GeminiWeekly == nil {
				item.GeminiWeekly = placeholderReadyMetric()
			}
			if item.ClaudeWeekly == nil {
				item.ClaudeWeekly = placeholderReadyMetric()
			}
		}

		if item.IsCurrent {
			cp := item
			currentAcc = &cp
		}
		accountsList = append(accountsList, item)
	}

	// Preserve GravitySwitch's user-configured order, with the active account first.
	ordered := make([]AccountQuota, 0, len(accountsList))
	if currentAcc != nil {
		ordered = append(ordered, *currentAcc)
	}
	for _, a := range accountsList {
		if currentAcc != nil && a.ID == currentAcc.ID {
			continue
		}
		ordered = append(ordered, a)
	}

	if maxUpdatedAt == 0 {
		maxUpdatedAt = nowMs
	}

	resp := &CockpitQuotaResponse{
		CurrentAccount: currentAcc,
		Accounts:       ordered,
		UpdatedAt:      maxUpdatedAt,
		AccountEpoch:   startEpoch,
	}
	writeQuotaCacheIfEpoch(cacheKey, startEpoch, resp, gravitySwitchCacheTTL)
	return resp, nil
}

func writeGravitySwitchActiveID(accountID string) error {
	if runtime.GOOS != "darwin" || strings.TrimSpace(os.Getenv("GRAVITYSWITCH_PLIST_PATH")) != "" {
		return nil
	}
	_, err := runGravitySwitchCmd("/usr/bin/defaults", "write", gravitySwitchDomain, "active", "-string", accountID)
	return err
}

func readGravitySwitchProfileSession(profileID string) ([]byte, error) {
	profilesDir, err := getGravitySwitchProfilesDir()
	if err != nil {
		return nil, err
	}
	sessionPath := filepath.Join(profilesDir, profileID, "home", ".gemini", "antigravity-cli", "antigravity-oauth-token-unified")
	raw, err := os.ReadFile(sessionPath)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Token struct {
			RefreshToken string `json:"refresh_token"`
		} `json:"token"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || strings.TrimSpace(payload.Token.RefreshToken) == "" {
		return nil, errors.New("gravityswitch session token missing refresh_token")
	}
	return raw, nil
}

func ensureUnifiedSessionMarkerFile() error {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return errors.New("cannot resolve home directory")
	}
	geminiDir := filepath.Join(home, ".gemini")
	if err := os.MkdirAll(geminiDir, 0o700); err != nil {
		return err
	}
	markerPath := filepath.Join(geminiDir, antigravityUnifiedFlagFileName)
	if _, err := os.Stat(markerPath); err == nil {
		return nil
	}
	return os.WriteFile(markerPath, nil, 0o600)
}

func publishGravitySwitchLogin(sessionRaw []byte, email, accountID string) error {
	if err := ensureUnifiedSessionMarkerFile(); err != nil {
		return fmt.Errorf("%w: ensure unified session marker: %v", ErrSwitchKeychainWriteFailed, err)
	}
	secret := "go-keyring-base64:" + base64.StdEncoding.EncodeToString(sessionRaw)
	if err := gravitySwitchWriteKeychainFn("gemini", geminiUnifiedKeyringAccount, secret); err != nil {
		return fmt.Errorf("%w: write unified keychain entry: %v", ErrSwitchKeychainWriteFailed, err)
	}
	syncGeminiGoogleAccounts(email)
	syncAntigravityAppStorageOnboarding(email, nil)
	if err := gravitySwitchWriteActiveFn(accountID); err != nil {
		slog.Warn("[GravitySwitch] failed to sync active account id in preferences", "err", err)
	}
	return nil
}

func restoreGravitySwitchOriginalAccount(origID, origEmail string, origSession []byte) error {
	slog.Warn(fmt.Sprintf("[GravitySwitch] attempting to restore original account %s (ID: %s)...", logx.MaskEmail(origEmail), origID))
	if err := quitAntigravityBeforeSwitch(); err != nil {
		return fmt.Errorf("quit Antigravity for rollback: %w", err)
	}
	if relaunchSettleDelay > 0 {
		time.Sleep(relaunchSettleDelay)
	}
	if err := publishGravitySwitchLogin(origSession, origEmail, origID); err != nil {
		return fmt.Errorf("restore keychain credentials: %w", err)
	}
	BumpAccountEpoch()
	InvalidateQuotaCache()
	if err := launchAntigravityFn(); err != nil {
		return fmt.Errorf("relaunch Antigravity for rollback: %w", err)
	}
	invalidateLanguageServerCache()
	if live, err := waitLiveUserEmailFn(15 * time.Second); err != nil {
		slog.Warn("[GravitySwitch] rollback verification timed out", "want", logx.MaskEmail(origEmail), "err", err)
	} else if !strings.EqualFold(strings.TrimSpace(live), origEmail) {
		return fmt.Errorf("rollback verification mismatch: got %s, want %s", logx.MaskEmail(live), logx.MaskEmail(origEmail))
	}
	BumpAccountEpoch()
	InvalidateQuotaCache()
	slog.Info(fmt.Sprintf("[GravitySwitch] restored original account %s", logx.MaskEmail(origEmail)))
	return nil
}

func switchAccountViaGravitySwitch(accountID string) error {
	if config.StrictAntigravityDataDirEnabled() {
		return ErrSwitchProfileIsolated
	}
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("%w: GravitySwitch is only supported on macOS", ErrSwitchGravitySwitchUnavailable)
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return errors.New("account_id is required")
	}
	if !IsSafeAccountIdentifier(accountID) {
		return errors.New("invalid account_id")
	}

	switchMu.Lock()
	defer switchMu.Unlock()
	defer clearStoppedLinuxServices()

	state, err := loadGravitySwitchState()
	if err != nil || state == nil || len(state.Entries) == 0 {
		return fmt.Errorf("%w: %v", ErrSwitchGravitySwitchUnavailable, err)
	}

	var target *gravitySwitchEntry
	var source *gravitySwitchEntry
	for i := range state.Entries {
		e := &state.Entries[i]
		if target == nil && (strings.EqualFold(e.ID, accountID) || strings.EqualFold(e.normalizedEmail(), accountID)) {
			target = e
		}
		if source == nil && state.ActiveID != "" && strings.EqualFold(e.ID, state.ActiveID) {
			source = e
		}
	}
	if target == nil || target.normalizedEmail() == "" {
		return fmt.Errorf("ACCOUNT_NOT_FOUND: %s", logx.MaskEmail(accountID))
	}

	sessionRaw, err := readGravitySwitchProfileSession(target.ID)
	defer clearBytes(sessionRaw)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrSwitchOAuthUnavailable, err)
	}
	if err := preSwitchLaunchCheckFn(); err != nil {
		return fmt.Errorf("relaunch pre-flight check: %w", err)
	}

	// Best-effort snapshot of the previous active account's credentials so we can roll back
	// cleanly if relaunch or post-switch login verification fails (mirroring GravitySwitch Session.swift).
	var origID, origEmail string
	var origSession []byte
	if source != nil && !strings.EqualFold(source.ID, target.ID) && source.normalizedEmail() != "" {
		if raw, rErr := readGravitySwitchProfileSession(source.ID); rErr == nil {
			origID = source.ID
			origEmail = source.normalizedEmail()
			origSession = raw
			defer clearBytes(origSession)
		} else {
			slog.Warn("[GravitySwitch] previous active account lacks rollback session; proceeding without rollback", "id", source.ID, "err", rErr)
		}
	}

	targetEmail := target.normalizedEmail()
	slog.Info(fmt.Sprintf("[GravitySwitch] Switching account to %s (ID: %s)...", logx.MaskEmail(targetEmail), target.ID))

	// 1. Stop Antigravity and language_server cleanly before writing active credentials.
	if err := quitAntigravityBeforeSwitch(); err != nil {
		if errors.Is(err, ErrAntigravityStillRunning) {
			return err
		}
		return fmt.Errorf("quit Antigravity before switch: %w", err)
	}
	if relaunchSettleDelay > 0 {
		time.Sleep(relaunchSettleDelay)
	}

	// 2. Write unified login token into macOS Keychain & sync helper metadata.
	//    If writing fails, reopen Antigravity so the desktop app is not left closed.
	if err := publishGravitySwitchLogin(sessionRaw, targetEmail, target.ID); err != nil {
		if reopenErr := launchAntigravityFn(); reopenErr != nil {
			slog.Warn("[GravitySwitch] failed to reopen Antigravity after keychain write error", "err", reopenErr)
		}
		return err
	}

	// 3. Bump epoch & invalidate caches both BEFORE and AFTER relaunch.
	BumpAccountEpoch()
	InvalidateQuotaCache()

	if err := launchAntigravityFn(); err != nil {
		if len(origSession) > 0 {
			if rbErr := restoreGravitySwitchOriginalAccount(origID, origEmail, origSession); rbErr != nil {
				slog.Error("[GravitySwitch] rollback after launch failure also failed", "err", rbErr)
			}
		}
		return err
	}
	invalidateLanguageServerCache()

	live, waitErr := waitLiveUserEmailFn(30 * time.Second)
	if waitErr != nil {
		slog.Warn("[GravitySwitch] GetUserStatus timed out after relaunch; live account verification pending", "want", logx.MaskEmail(targetEmail), "err", waitErr)
		invalidateLanguageServerCache()
		BumpAccountEpoch()
		InvalidateQuotaCache()
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(live), targetEmail) {
		mismatchErr := fmt.Errorf("%w: Antigravity still signed in as %s, expected %s", ErrSwitchVerificationMismatch, logx.MaskEmail(live), logx.MaskEmail(targetEmail))
		if len(origSession) > 0 {
			if rbErr := restoreGravitySwitchOriginalAccount(origID, origEmail, origSession); rbErr != nil {
				slog.Error("[GravitySwitch] rollback after verification mismatch failed", "err", rbErr)
				return fmt.Errorf("%w (rollback failed: %v)", mismatchErr, rbErr)
			}
			return fmt.Errorf("%w (restored original account)", mismatchErr)
		}
		return mismatchErr
	}

	BumpAccountEpoch()
	InvalidateQuotaCache()
	slog.Info(fmt.Sprintf("[GravitySwitch] account switch completed and verified for %s", logx.MaskEmail(live)))
	return nil
}
