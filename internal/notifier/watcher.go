package notifier

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"antigravity-mobile/internal/proxy"
)

const (
	actionNotifyCooldown          = 20 * time.Second
	pendingApprovalPollTTL        = 2 * time.Hour
	defaultBgTextWaitTTL          = 10 * time.Minute
	defaultBgWaitMaxTTL           = 2 * time.Hour
	watcherAlertQueueSize         = 64
	watcherAlertWorkers           = 4
	watcherDetailFetchConcurrency = 4
	defaultCacheGuardInterval     = 15 * time.Second
	defaultSwarmIdleGrace         = 8 * time.Second
	swarmRecentActivityWindow     = 15 * time.Minute
	defaultReactiveScanMinGap        = 800 * time.Millisecond
	defaultSteadyDetailInterval      = 3 * time.Second
	steadyDetailCacheMaxAge          = 2 * time.Second
	defaultSleepGuardStallTimeout    = 45 * time.Minute
	defaultSleepGuardApprovalTimeout = 10 * time.Minute
)

type sessionTrackingState struct {
	lastStatus              string
	lastSteps               int
	title                   string
	waitingForBackground    bool
	waitingBgSince          time.Time
	waitingBgProgressSig    string
	wasWaitingSwarm         bool
	swarmIdleSince          time.Time
	swarmLastModNano        int64
	pendingApprovalKey      string
	pendingApprovalSince    time.Time
	fetchRetryCount         int
	actionRetryAfter        time.Time
	lastCacheGuardCheckAt   time.Time
	lastProgressAt          time.Time
	lastProgressSig         string
	lastDetailFetchAt       time.Time
	lastSummaryNotFullyIdle bool
	lastSummaryBgTaskCount  int
	lastUpdated             time.Time
}

// Watcher continuously monitors Antigravity sessions in the background
// to detect when tasks complete or require user approvals.
type Watcher struct {
	mu                 sync.RWMutex
	proxy              *proxy.Proxy
	notifier           *Notifier
	knownSessions      map[string]*sessionTrackingState
	hasInitialSync     bool
	initialSyncAt      time.Time
	lastActivityAt     time.Time
	onActivity         func(active bool)
	alertCh            chan func()
	cacheGuardInterval time.Duration
	stallThreshold     time.Duration
	stallBgThreshold   time.Duration
	bgTextWaitTTL           time.Duration
	bgWaitMaxTTL            time.Duration
	swarmIdleGrace          time.Duration
	reactiveScanMinGap      time.Duration
	steadyDetailInterval    time.Duration
	steadyDetailCacheMaxAge time.Duration
	sleepGuardStallTimeout  time.Duration
	nowFunc                 func() time.Time
}

func (w *Watcher) now() time.Time {
	if w != nil && w.nowFunc != nil {
		return w.nowFunc()
	}
	return time.Now()
}

func (w *Watcher) effectiveCacheGuardInterval() time.Duration {
	if w.cacheGuardInterval > 0 {
		return w.cacheGuardInterval
	}
	return defaultCacheGuardInterval
}

func (w *Watcher) effectiveSwarmIdleGrace() time.Duration {
	if w != nil && w.swarmIdleGrace > 0 {
		return w.swarmIdleGrace
	}
	return defaultSwarmIdleGrace
}

func (w *Watcher) effectiveStallThreshold() time.Duration {
	if w.stallThreshold > 0 {
		return w.stallThreshold
	}
	mins := DefaultStallAlertMinutes()
	if mins <= 0 {
		return 0
	}
	return time.Duration(mins) * time.Minute
}

func (w *Watcher) effectiveStallBgThreshold() time.Duration {
	if w.stallBgThreshold > 0 {
		return w.stallBgThreshold
	}
	mins := DefaultStallBgAlertMinutes()
	if mins <= 0 {
		return 0
	}
	return time.Duration(mins) * time.Minute
}

func (w *Watcher) effectiveBgTextWaitTTL() time.Duration {
	if w != nil && w.bgTextWaitTTL > 0 {
		return w.bgTextWaitTTL
	}
	return defaultBgTextWaitTTL
}

func (w *Watcher) effectiveBgWaitMaxTTL() time.Duration {
	if w != nil && w.bgWaitMaxTTL > 0 {
		return w.bgWaitMaxTTL
	}
	return defaultBgWaitMaxTTL
}

func (w *Watcher) effectiveReactiveScanMinGap() time.Duration {
	if w != nil && w.reactiveScanMinGap > 0 {
		return w.reactiveScanMinGap
	}
	return defaultReactiveScanMinGap
}

func (w *Watcher) effectiveSteadyDetailInterval() time.Duration {
	if w != nil && w.steadyDetailInterval > 0 {
		return w.steadyDetailInterval
	}
	return defaultSteadyDetailInterval
}

func (w *Watcher) effectiveSteadyDetailCacheMaxAge() time.Duration {
	if w != nil && w.steadyDetailCacheMaxAge > 0 {
		return w.steadyDetailCacheMaxAge
	}
	return steadyDetailCacheMaxAge
}

func hasActiveBackgroundCommand(tasks []proxy.RunningTaskItem) bool {
	for _, t := range tasks {
		if t.IsDaemon {
			continue
		}
		if strings.TrimSpace(t.CommandLine) != "" ||
			strings.TrimSpace(t.LogURI) != "" ||
			strings.TrimSpace(t.ToolSummary) != "" ||
			strings.TrimSpace(t.ToolAction) != "" {
			return true
		}
	}
	return false
}

func progressSignatureForDetails(steps int, details *proxy.TrajectoryDetails) string {
	if details == nil {
		return fmt.Sprintf("s:%d", steps)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "s:%d/%d/t:%d|f:%s@%s", steps, details.TotalSteps, details.TotalTools, details.ActiveFocus, details.ActiveFocusStarted)
	if details.ActivePlan != nil {
		fmt.Fprintf(&b, "|p:%d/%d/%d", details.ActivePlan.DoneCount, details.ActivePlan.TotalCount, len(details.ActivePlan.Items))
		for _, ps := range details.ActivePlan.Items {
			b.WriteByte(',')
			b.WriteString(ps.Status)
		}
	}
	fmt.Fprintf(&b, "|m:%d", len(details.AllMessages))
	if n := len(details.AllMessages); n > 0 {
		last := details.AllMessages[n-1]
		fmt.Fprintf(&b, "(%s:%d:%d:%d)", last.ID, len(last.Text), len(last.Thinking), len(last.ToolDetails))
	}
	if len(details.RunningTasks) > 0 {
		fmt.Fprintf(&b, "|rt:%d", len(details.RunningTasks))
		for _, rt := range details.RunningTasks {
			b.WriteByte(',')
			b.WriteString(rt.ID)
			fmt.Fprintf(&b, ":%d", rt.StepIndex)
		}
	}
	return b.String()
}

// NewWatcher creates a new background Watcher instance.
func NewWatcher(p *proxy.Proxy, n *Notifier) *Watcher {
	if p != nil && n != nil {
		n.SetUpstreamCLIChecker(p.IsCLIUpstream)
		n.SetUpstreamAppIdentityResolver(p.UpstreamDesktopAppIdentity)
		n.SetApprovalPendingVerifier(func(cascadeID, approvalKey string) (bool, *proxy.TrajectoryDetails) {
			if proxy.IsCascadeDeletedOrEvicted(cascadeID) {
				return false, nil
			}
			details, err := p.FetchTrajectoryDetails(cascadeID, 250*time.Millisecond)
			if err != nil || details == nil {
				if errors.Is(err, proxy.ErrUpstreamCascadeNotFound) || proxy.IsCascadeDeletedOrEvicted(cascadeID) {
					return false, nil
				}
				// Transient fetch error -> fail-open so urgent delayed approvals are never silently lost.
				return true, nil
			}
			curKey := approvalKeyForDetails(details)
			if curKey == "" {
				return false, details
			}
			if approvalKey != "" && curKey != approvalKey {
				return false, details
			}
			return true, details
		})
	}
	return &Watcher{
		proxy:         p,
		notifier:      n,
		knownSessions: make(map[string]*sessionTrackingState),
	}
}

// SetOnActivityChange registers a callback invoked after each scan with whether any
// Antigravity session on this host is currently running or waiting on a background task.
func (w *Watcher) SetOnActivityChange(fn func(active bool)) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.onActivity = fn
	w.mu.Unlock()
}

func (w *Watcher) effectiveSleepGuardStallTimeout() time.Duration {
	if w != nil && w.sleepGuardStallTimeout > 0 {
		return w.sleepGuardStallTimeout
	}
	return defaultSleepGuardStallTimeout
}

// hasActiveSleepGuardSession reports whether at least one active session is still making
// recent progress (or a remote client is actively streaming), preventing stalled overnight
// or unattended approval-waiting sessions from pinning macOS caffeinate indefinitely.
func (w *Watcher) hasActiveSleepGuardSession(now time.Time) bool {
	if w == nil {
		return false
	}
	if w.proxy != nil && w.proxy.HasAnyActiveDeviceStream() {
		return true
	}
	stallLimit := w.effectiveSleepGuardStallTimeout()
	w.mu.RLock()
	defer w.mu.RUnlock()
	for _, st := range w.knownSessions {
		if st.lastStatus == "CASCADE_RUN_STATUS_RUNNING" {
			if st.pendingApprovalKey != "" && !st.pendingApprovalSince.IsZero() && now.Sub(st.pendingApprovalSince) >= defaultSleepGuardApprovalTimeout {
				continue
			}
			lastAct := st.lastProgressAt
			if lastAct.IsZero() {
				lastAct = st.lastUpdated
			}
			if lastAct.IsZero() || now.Sub(lastAct) < stallLimit {
				return true
			}
		} else if st.waitingForBackground {
			lastAct := st.waitingBgSince
			if st.swarmLastModNano > 0 {
				if workerAt := time.Unix(0, st.swarmLastModNano); workerAt.After(lastAct) {
					lastAct = workerAt
				}
			}
			if lastAct.IsZero() {
				lastAct = st.lastUpdated
			}
			if lastAct.IsZero() || now.Sub(lastAct) < stallLimit {
				return true
			}
		}
	}
	return false
}

func (w *Watcher) notifyActivity(active bool) {
	w.mu.RLock()
	fn := w.onActivity
	w.mu.RUnlock()
	if fn != nil {
		fn(active)
	}
}

// IdleSince reports the timestamp since which no Antigravity session on this host has been
// running or advancing steps. It returns (_, false) if the watcher has not completed its
// initial sync or if any session is currently running / waiting on a background task.
func (w *Watcher) IdleSince() (time.Time, bool) {
	if w == nil {
		return time.Time{}, false
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if !w.hasInitialSync {
		return time.Time{}, false
	}
	for _, st := range w.knownSessions {
		if st.lastStatus == "CASCADE_RUN_STATUS_RUNNING" || st.waitingForBackground {
			return time.Time{}, false
		}
	}
	since := w.initialSyncAt
	if w.lastActivityAt.After(since) {
		since = w.lastActivityAt
	}
	if since.IsZero() {
		return time.Time{}, false
	}
	return since, true
}

// dispatchAlert dispatches high-priority state-transition notifications (Action / Proceed / Completed / Failed / EndSession)
// to the dedicated multi-worker alert pool, isolated from routine Live Activity updates.
// Returns false if the bounded queue is full so callers can retain previous state and retry on the next tick.
func (w *Watcher) dispatchAlert(fn func()) bool {
	w.mu.RLock()
	ch := w.alertCh
	w.mu.RUnlock()
	if ch == nil {
		// Synchronous fallback for direct unit-test scanOnce() calls
		fn()
		return true
	}
	select {
	case ch <- fn:
		return true
	default:
		slog.Warn("[Watcher] Critical alert dispatch queue full, deferring state transition for next tick retry")
		return false
	}
}

// dispatchLiveUpdate routes routine Live Activity updates to the per-cascade single-slot latest-wins coalescer
// and any attached Hub relay hook.
func (w *Watcher) dispatchLiveUpdate(details *proxy.TrajectoryDetails) {
	if details == nil || w.notifier == nil {
		return
	}
	w.mu.RLock()
	ch := w.alertCh
	w.mu.RUnlock()
	la := w.notifier.LiveActivity()
	if ch == nil {
		snap := *details
		if la != nil && la.IsActive() {
			la.SyncFromDetails(context.Background(), &snap)
		}
		w.notifier.mu.RLock()
		hook := w.notifier.hubLiveUpdate
		w.notifier.mu.RUnlock()
		if hook != nil {
			hook(&snap)
		}
		return
	}
	w.notifier.EmitLiveUpdate(details)
}

// Start initiates the background monitoring loop in a separate goroutine.
func (w *Watcher) Start(ctx context.Context) {
	w.mu.RLock()
	hasActivityHook := w.onActivity != nil
	w.mu.RUnlock()
	if !w.notifier.IsEnabled() && !w.notifier.HasLiveActivityTargets() && !w.notifier.CanActivateDynamically() && !w.hasPersistentCacheAudit() && !hasActivityHook {
		return
	}
	go w.run(ctx)
}

func (w *Watcher) hasPersistentCacheAudit() bool {
	if w == nil || w.notifier == nil || !w.notifier.IsCacheMissMonitoringActive() {
		return false
	}
	aud := w.notifier.CacheMissAuditor()
	return aud != nil && (aud.ReportPath() != "" || aud.StatePath() != "")
}

func (w *Watcher) run(ctx context.Context) {
	alertCh := make(chan func(), watcherAlertQueueSize)
	w.mu.Lock()
	w.alertCh = alertCh
	w.mu.Unlock()
	for i := 0; i < watcherAlertWorkers; i++ {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case fn := <-alertCh:
					if fn != nil {
						fn()
					}
				}
			}
		}()
	}

	cleanupTicker := time.NewTicker(15 * time.Minute)
	defer cleanupTicker.Stop()
	defer w.notifier.CloseDeferredApprovals()

	scanTicker := time.NewTicker(3500 * time.Millisecond)
	defer scanTicker.Stop()

	sumWake, unsubSum := w.proxy.SubscribeSummaryUpdates()
	defer unsubSum()

	maxAge := 1500 * time.Millisecond
	lastReactiveScan := time.Time{}
	adjustScanCadence := func(runningCount int) {
		reactiveLive := w.proxy.IsReactiveSummariesLive()
		if runningCount > 0 {
			if reactiveLive {
				// JetboxSubscribeToSummaries updates allTrajectories in-place on every frame;
				// keep a generous fallback resync window instead of forcing full RPCs every 2.5s.
				maxAge = 15 * time.Second
				scanTicker.Reset(2500 * time.Millisecond)
			} else {
				maxAge = 400 * time.Millisecond
				scanTicker.Reset(1500 * time.Millisecond)
			}
		} else {
			if reactiveLive {
				maxAge = 30 * time.Second
			} else {
				maxAge = 1500 * time.Millisecond
			}
			scanTicker.Reset(5000 * time.Millisecond)
		}
	}
	for {
		select {
		case <-ctx.Done():
			w.notifier.CloseDeferredApprovals()
			slog.Info("[Watcher] Session watcher stopped")
			return
		case <-cleanupTicker.C:
			w.notifier.Dedup().Cleanup(4 * time.Hour)
			w.notifier.CleanupDeferredState(4 * time.Hour)
			if la := w.notifier.LiveActivity(); la != nil {
				la.CleanupStaleTracks(4 * time.Hour)
			}
			if aud := w.notifier.CacheMissAuditor(); aud != nil {
				aud.ExpireStale(cacheMissAuditStaleAge, w.now())
			}
			w.cleanupKnownSessions()
		case <-sumWake:
			if wait := w.effectiveReactiveScanMinGap() - time.Since(lastReactiveScan); wait > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
			}
			lastReactiveScan = time.Now()
			// Reactive summary stream already updated allTrajectories in-place; read cached snapshot without forcing extra RPC.
			reactiveMaxAge := 1500 * time.Millisecond
			if w.proxy.IsReactiveSummariesLive() {
				reactiveMaxAge = 15 * time.Second
			}
			adjustScanCadence(w.scanOnceWithMaxAge(reactiveMaxAge))
		case <-scanTicker.C:
			lastReactiveScan = time.Now()
			adjustScanCadence(w.scanOnceWithMaxAge(maxAge))
		}
	}
}

func (w *Watcher) scanOnce() int {
	return w.scanOnceWithMaxAge(0)
}

type watcherDetailJob struct {
	id                       string
	status                   string
	steps                    int
	title                    string
	hasSubagent              bool
	summaryNotFullyIdle      bool
	summaryBgTaskCount       int
	swarmState               *proxy.SwarmActivityState
	prev                     *sessionTrackingState
	existed                  bool
	prevStatus               string
	prevSteps                int
	wasWaitingBg             bool
	waitingBgSince           time.Time
	waitingBgProgressSig     string
	wasWaitingSwarm          bool
	prevSwarmIdleSince       time.Time
	prevSwarmLastModNano     int64
	prevPendingApprovalKey   string
	prevPendingApprovalSince time.Time
	prevRetries              int
	cooldownUntil            time.Time
	lastCacheGuardCheckAt    time.Time
	lastProgressAt           time.Time
	lastProgressSig          string
	detailMaxAge             time.Duration
}

func approvalKeyForDetails(details *proxy.TrajectoryDetails) string {
	if details == nil {
		return ""
	}
	if hasActiveInteraction(details) {
		return fmt.Sprintf("pi:%d:%s", details.PendingInteraction.StepIndex, details.PendingInteraction.Type)
	}
	if hasActiveProceed(details) {
		return fmt.Sprintf("proceed:%d", details.TotalSteps)
	}
	return ""
}

type watcherDetailResult struct {
	details *proxy.TrajectoryDetails
	err     error
}

func isSnapshotSummaryArchived(archivedIDs map[string]bool, id string, summaryArchived bool) bool {
	if archivedIDs != nil {
		return archivedIDs[id]
	}
	return proxy.IsCascadeArchivedFlag(id, summaryArchived)
}

func (w *Watcher) scanOnceWithMaxAge(summaryMaxAge time.Duration) int {
	port, _ := w.proxy.ActiveUpstream()
	if port == 0 {
		w.notifyActivity(false)
		return 0
	}

	now := w.now()

	snap, err := w.proxy.FetchWatcherLightweightSnapshot(summaryMaxAge, now)
	if err != nil {
		return 0
	}
	summaries := snap.Summaries
	runningSubagents := snap.RunningSubagents
	swarmStates := snap.SwarmStates
	archivedIDs := snap.ArchivedIDs
	isSummaryArchived := func(id string, summaryArchived bool) bool {
		return isSnapshotSummaryArchived(archivedIDs, id, summaryArchived)
	}
	if len(summaries) == 0 {
		hasOrphanPending := false
		w.mu.RLock()
		if w.hasInitialSync {
			for _, st := range w.knownSessions {
				if st != nil && (st.pendingApprovalKey != "" || st.lastStatus == "CASCADE_RUN_STATUS_RUNNING" || st.waitingForBackground) {
					hasOrphanPending = true
					break
				}
			}
		}
		w.mu.RUnlock()
		if !hasOrphanPending {
			w.notifyActivity(false)
			return 0
		}
	}

	// 1. Initial baseline synchronization:
	// Record already-completed historical sessions so we don't spam notifications on startup.
	w.mu.Lock()
	if !w.hasInitialSync {
		var deferred []func()
		for id, s := range summaries {
			status := s.Status
			steps := s.StepCount
			title := extractWatcherTitle(s)
			sw := swarmStates[id]
			summaryNotFullyIdle := s.NotFullyIdle
			summaryBgTaskCount := s.BackgroundTaskCount
			hasActiveChild := runningSubagents[id] || s.HasRunningSubagents || (sw != nil && sw.IsActivelyWorking())
			isArchived := isSummaryArchived(id, s.Archived)

			if !isArchived && (status == "CASCADE_RUN_STATUS_RUNNING" || hasActiveChild || len(w.knownSessions) < 300) {
				stEntry := &sessionTrackingState{
					lastStatus:  status,
					lastSteps:   steps,
					title:       title,
					lastUpdated: now,
				}
				if status != "CASCADE_RUN_STATUS_RUNNING" && hasActiveChild {
					stEntry.waitingForBackground = true
					stEntry.wasWaitingSwarm = sw != nil && sw.HasSwarm && sw.LiveWorkerCount > 0
					stEntry.swarmLastModNano = swarmStateModNano(sw)
				}
				w.knownSessions[id] = stEntry
			}

			// Pre-mark completed sessions in dedup cache
			if isArchived || (status != "CASCADE_RUN_STATUS_RUNNING" && !hasActiveChild) {
				w.notifier.Dedup().Record(fmt.Sprintf("done:%s:%d", id, steps))
				// If a session finished or was archived while the gateway was restarting, reconcile any leftover Live Activity state.
				if isArchived {
					if la := w.notifier.LiveActivity(); la != nil && la.HasStateForCascade(id) {
						cid, dTitle, st := id, title, steps
						deferred = append(deferred, func() {
							la.EndSessionImmediate(context.Background(), cid, dTitle, "COMPLETED", st)
						})
					}
				} else if !hasActiveChild {
					if la := w.notifier.LiveActivity(); la != nil && la.HasStateForCascade(id) {
						cid, dTitle, st, summaryStatus := id, title, steps, status
						initSig := CascadeProgressSignals{
							HasRunningSubagents: false,
							SummaryNotFullyIdle: summaryNotFullyIdle,
							SummaryBgTaskCount:  summaryBgTaskCount,
							SwarmState:          sw,
						}
						deferred = append(deferred, func() {
							details, err := w.proxy.FetchTrajectoryDetails(cid, 250*time.Millisecond)
							if err == nil && details != nil {
								if hasActiveInteraction(details) || hasActiveProceed(details) {
									la.SyncFromDetails(context.Background(), details)
									return
								}
								if inProg, _ := IsCascadeInProgressWithSignals(details, initSig); inProg {
									la.SyncFromDetails(context.Background(), details)
									return
								}
								finalStatus := "COMPLETED"
								if hasActiveError(details) {
									finalStatus = "FAILED"
								} else if isCanceledRunStatus(details.Status) || isCanceledRunStatus(summaryStatus) {
									finalStatus = "CANCELLED"
								}
								la.EndSession(context.Background(), cid, details.Title, finalStatus, details.TotalSteps)
								return
							}
							fallbackStatus := "COMPLETED"
							if isCanceledRunStatus(summaryStatus) {
								fallbackStatus = "CANCELLED"
							} else if summaryStatus == "CASCADE_RUN_STATUS_FAILED" || summaryStatus == "CASCADE_RUN_STATUS_ERROR" {
								fallbackStatus = "FAILED"
							}
							la.EndSession(context.Background(), cid, dTitle, fallbackStatus, st)
						})
					}
				}
			}
		}
		w.hasInitialSync = true
		w.initialSyncAt = now
		initialRunning := false
		for _, st := range w.knownSessions {
			if st.lastStatus == "CASCADE_RUN_STATUS_RUNNING" || st.waitingForBackground {
				w.lastActivityAt = now
				initialRunning = true
				break
			}
		}
		w.mu.Unlock()
		w.notifyActivity(initialRunning)
		for _, fn := range deferred {
			_ = w.dispatchAlert(fn)
		}
		return 0
	}
	w.mu.Unlock()

	runningCount := 0
	activitySeen := false
	hasAlert := w.notifier.IsEnabled()
	hasLive := w.notifier.HasLiveActivityTargets()
	hasCacheAudit := w.notifier.IsCacheMissMonitoringActive() && (hasAlert || hasLive || w.hasPersistentCacheAudit())

	var jobs []watcherDetailJob

	// 2. Pass 1: fast state scan & collect active/transitioning sessions requiring detail fetch
	for id, s := range summaries {
		status := s.Status
		steps := s.StepCount
		title := extractWatcherTitle(s)
		sw := swarmStates[id]
		summaryNotFullyIdle := s.NotFullyIdle
		summaryBgTaskCount := s.BackgroundTaskCount
		hasSubagent := runningSubagents[id] || s.HasRunningSubagents || (sw != nil && sw.IsActivelyWorking())

		if isSummaryArchived(id, s.Archived) {
			var prevPendingKey string
			w.mu.Lock()
			if prev, exists := w.knownSessions[id]; exists {
				prevPendingKey = prev.pendingApprovalKey
				delete(w.knownSessions, id)
			}
			w.mu.Unlock()

			if prevPendingKey != "" && hasAlert {
				cid, dismissKey := id, prevPendingKey
				_ = w.dispatchAlert(func() {
					_ = w.notifier.NotifyDismissApproval(cid, dismissKey)
				})
			}
			if hasLive {
				if la := w.notifier.LiveActivity(); la != nil && la.HasStateForCascade(id) {
					cid, dTitle, st := id, title, steps
					_ = w.dispatchAlert(func() {
						la.EndSessionImmediate(context.Background(), cid, dTitle, "COMPLETED", st)
					})
				}
			}
			continue
		}

		w.mu.Lock()
		prev, exists := w.knownSessions[id]
		if !exists {
			// Do not re-insert unchanged idle/evicted historical sessions into knownSessions;
			// track them once they actually transition to RUNNING or have active subagents/Swarm work.
			if status != "CASCADE_RUN_STATUS_RUNNING" && !hasSubagent {
				w.mu.Unlock()
				continue
			}
			prev = &sessionTrackingState{
				lastStatus:  "CASCADE_RUN_STATUS_INITIAL",
				lastSteps:   0,
				title:       title,
				lastUpdated: now,
			}
			w.knownSessions[id] = prev
		}
		prevStatus := prev.lastStatus
		prevSteps := prev.lastSteps
		wasWaitingBg := prev.waitingForBackground
		waitingBgSince := prev.waitingBgSince
		waitingBgProgressSig := prev.waitingBgProgressSig
		wasWaitingSwarm := prev.wasWaitingSwarm
		prevSwarmIdleSince := prev.swarmIdleSince
		prevSwarmLastModNano := prev.swarmLastModNano
		prevPendingKey := prev.pendingApprovalKey
		prevPendingSince := prev.pendingApprovalSince
		prevRetries := prev.fetchRetryCount
		cooldownUntil := prev.actionRetryAfter
		lastCacheGuardCheckAt := prev.lastCacheGuardCheckAt
		lastProgressAt := prev.lastProgressAt
		lastProgressSig := prev.lastProgressSig
		lastDetailFetchAt := prev.lastDetailFetchAt
		lastSummaryNotFullyIdle := prev.lastSummaryNotFullyIdle
		lastSummaryBgTaskCount := prev.lastSummaryBgTaskCount

		if status == "CASCADE_RUN_STATUS_RUNNING" ||
			(exists && steps > prevSteps) ||
			(prevStatus == "CASCADE_RUN_STATUS_RUNNING" && status != "CASCADE_RUN_STATUS_RUNNING") ||
			wasWaitingBg || hasSubagent {
			activitySeen = true
		}

		watchPendingApproval := prevPendingKey != "" &&
			(prevPendingSince.IsZero() || now.Sub(prevPendingSince) <= pendingApprovalPollTTL || status != prevStatus || steps != prevSteps)

		needsDetail := (hasAlert || hasLive || hasCacheAudit) &&
			(status == "CASCADE_RUN_STATUS_RUNNING" ||
				(prevStatus == "CASCADE_RUN_STATUS_RUNNING" && status != "CASCADE_RUN_STATUS_RUNNING") ||
				wasWaitingBg ||
				hasSubagent ||
				watchPendingApproval)

		// Throttle steady-state full trajectory refetches on background periodic/reactive scans:
		// when status, steps, async-work flags and Swarm timestamps have not changed, avoid
		// re-downloading and streaming-decoding multi-megabyte trajectories every 250ms.
		summaryChanged := !exists ||
			status != prevStatus ||
			steps != prevSteps ||
			prevRetries > 0 ||
			lastDetailFetchAt.IsZero() ||
			lastSummaryNotFullyIdle != summaryNotFullyIdle ||
			lastSummaryBgTaskCount != summaryBgTaskCount ||
			swarmStateModNano(sw) != prevSwarmLastModNano

		detailMaxAge := 250 * time.Millisecond
		if needsDetail && !summaryChanged && summaryMaxAge > 0 {
			if now.Sub(lastDetailFetchAt) < w.effectiveSteadyDetailInterval() {
				if status == "CASCADE_RUN_STATUS_RUNNING" || hasSubagent || wasWaitingBg {
					runningCount++
					prev.lastUpdated = now
				}
				if title != "" && title != MsgUntitledSession {
					prev.title = title
				}
				w.mu.Unlock()
				continue
			}
			detailMaxAge = w.effectiveSteadyDetailCacheMaxAge()
		}

		if !needsDetail {
			if status == "CASCADE_RUN_STATUS_RUNNING" || hasSubagent {
				runningCount++
			}
			if status != "CASCADE_RUN_STATUS_RUNNING" && hasSubagent {
				prev.waitingForBackground = true
			}
			if !exists || prevStatus != status || prevSteps != steps || status == "CASCADE_RUN_STATUS_RUNNING" || hasSubagent {
				prev.lastUpdated = now
			}
			prev.lastStatus = status
			prev.lastSteps = steps
			if title != "" && title != MsgUntitledSession {
				prev.title = title
			}
			w.mu.Unlock()
			continue
		}
		w.mu.Unlock()

		jobs = append(jobs, watcherDetailJob{
			id:                       id,
			status:                   status,
			steps:                    steps,
			title:                    title,
			hasSubagent:              hasSubagent,
			summaryNotFullyIdle:      summaryNotFullyIdle,
			summaryBgTaskCount:       summaryBgTaskCount,
			swarmState:               sw,
			prev:                     prev,
			existed:                  exists,
			prevStatus:               prevStatus,
			prevSteps:                prevSteps,
			wasWaitingBg:             wasWaitingBg,
			waitingBgSince:           waitingBgSince,
			waitingBgProgressSig:     waitingBgProgressSig,
			wasWaitingSwarm:          wasWaitingSwarm,
			prevSwarmIdleSince:       prevSwarmIdleSince,
			prevSwarmLastModNano:     prevSwarmLastModNano,
			prevPendingApprovalKey:   prevPendingKey,
			prevPendingApprovalSince: prevPendingSince,
			prevRetries:              prevRetries,
			cooldownUntil:            cooldownUntil,
			lastCacheGuardCheckAt:    lastCacheGuardCheckAt,
			lastProgressAt:           lastProgressAt,
			lastProgressSig:          lastProgressSig,
			detailMaxAge:             detailMaxAge,
		})
	}

	// Track any active/pending session (unresolved pendingApprovalKey, RUNNING, waitingForBackground,
	// or active Live Activity) that disappeared from top-level summaries (e.g. deleted externally by
	// desktop/raft.build or reclassified as a child subagent after initial fetch) so IdleSince(),
	// pending approvals, and Live Activities can never wedge permanently.
	type orphanPendingCheck struct {
		id           string
		prev         *sessionTrackingState
		title        string
		steps        int
		pendingKey   string
		wasWaitingBg bool
	}
	type evictedKnownSession struct {
		id         string
		title      string
		steps      int
		pendingKey string
	}
	var orphanChecks []orphanPendingCheck
	var evictedKnown []evictedKnownSession
	w.mu.Lock()
	for id, st := range w.knownSessions {
		if _, inSummaries := summaries[id]; inSummaries {
			continue
		}
		if st == nil {
			delete(w.knownSessions, id)
			continue
		}
		if proxy.IsCascadeDeletedOrEvicted(id) {
			evictedKnown = append(evictedKnown, evictedKnownSession{
				id:         id,
				title:      st.title,
				steps:      st.lastSteps,
				pendingKey: st.pendingApprovalKey,
			})
			delete(w.knownSessions, id)
			continue
		}
		isActive := st.lastStatus == "CASCADE_RUN_STATUS_RUNNING" || st.waitingForBackground
		if st.pendingApprovalKey == "" && !isActive {
			continue
		}
		orphanChecks = append(orphanChecks, orphanPendingCheck{
			id:           id,
			prev:         st,
			title:        st.title,
			steps:        st.lastSteps,
			pendingKey:   st.pendingApprovalKey,
			wasWaitingBg: st.waitingForBackground,
		})
	}
	w.mu.Unlock()
	for _, ev := range evictedKnown {
		if ev.pendingKey != "" && hasAlert {
			cid, dismissKey := ev.id, ev.pendingKey
			_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
		}
		if hasLive {
			if la := w.notifier.LiveActivity(); la != nil && la.HasStateForCascade(ev.id) {
				cid, dTitle, stSteps := ev.id, ev.title, ev.steps
				_ = w.dispatchAlert(func() {
					la.EndSessionImmediate(context.Background(), cid, dTitle, "CANCELLED", stSteps)
				})
			}
		}
	}
	for _, oc := range orphanChecks {
		if proxy.IsCascadeDeletedOrEvicted(oc.id) {
			if oc.pendingKey != "" && hasAlert {
				cid, dismissKey := oc.id, oc.pendingKey
				_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
			}
			if hasLive {
				if la := w.notifier.LiveActivity(); la != nil && la.HasStateForCascade(oc.id) {
					cid, dTitle, stSteps := oc.id, oc.title, oc.steps
					_ = w.dispatchAlert(func() {
						la.EndSessionImmediate(context.Background(), cid, dTitle, "CANCELLED", stSteps)
					})
				}
			}
			w.mu.Lock()
			if st, ok := w.knownSessions[oc.id]; ok && st == oc.prev {
				delete(w.knownSessions, oc.id)
			}
			w.mu.Unlock()
			continue
		}
		d, fErr := w.proxy.FetchTrajectoryDetails(oc.id, 250*time.Millisecond)
		if fErr != nil || d == nil {
			isConfirmedGone := errors.Is(fErr, proxy.ErrUpstreamCascadeNotFound) || proxy.IsCascadeDeletedOrEvicted(oc.id)
			w.mu.Lock()
			retries := 0
			if st, ok := w.knownSessions[oc.id]; ok && st == oc.prev {
				if isConfirmedGone {
					delete(w.knownSessions, oc.id)
				} else {
					st.fetchRetryCount++
					retries = st.fetchRetryCount
					if retries > 3 {
						st.pendingApprovalKey = ""
						st.pendingApprovalSince = time.Time{}
						st.waitingForBackground = false
						st.wasWaitingSwarm = false
						st.swarmIdleSince = time.Time{}
						st.fetchRetryCount = 0
						if st.lastStatus == "CASCADE_RUN_STATUS_RUNNING" {
							st.lastStatus = "CASCADE_RUN_STATUS_IDLE"
						}
					}
				}
			}
			w.mu.Unlock()
			if isConfirmedGone {
				if oc.pendingKey != "" && hasAlert {
					cid, dismissKey := oc.id, oc.pendingKey
					_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
				}
				if hasLive {
					if la := w.notifier.LiveActivity(); la != nil && la.HasStateForCascade(oc.id) {
						cid, dTitle, stSteps := oc.id, oc.title, oc.steps
						_ = w.dispatchAlert(func() {
							la.EndSessionImmediate(context.Background(), cid, dTitle, "CANCELLED", stSteps)
						})
					}
				}
			} else if retries > 3 && oc.pendingKey != "" && hasAlert {
				cid, dismissKey := oc.id, oc.pendingKey
				_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
			} else if retries <= 3 {
				runningCount++
			}
			continue
		}
		curKey := approvalKeyForDetails(d)
		stillRunning := d.Status == "CASCADE_RUN_STATUS_RUNNING"
		stillWaitingBg := false
		if oc.wasWaitingBg && !stillRunning {
			stillWaitingBg, _ = IsCascadeInProgressWithSignals(d, CascadeProgressSignals{})
		}
		if oc.pendingKey != "" && curKey == "" {
			if hasAlert {
				cid, dismissKey := oc.id, oc.pendingKey
				_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
			}
		}
		w.mu.Lock()
		if st, ok := w.knownSessions[oc.id]; ok && st == oc.prev {
			st.fetchRetryCount = 0
			if curKey == "" {
				st.pendingApprovalKey = ""
				st.pendingApprovalSince = time.Time{}
			} else if curKey != st.pendingApprovalKey {
				st.pendingApprovalKey = curKey
				st.pendingApprovalSince = now
			}
			if d.Status != "" {
				st.lastStatus = d.Status
			} else if !stillRunning && st.lastStatus == "CASCADE_RUN_STATUS_RUNNING" {
				st.lastStatus = "CASCADE_RUN_STATUS_IDLE"
			}
			if !stillWaitingBg {
				st.waitingForBackground = false
				st.wasWaitingSwarm = false
				st.swarmIdleSince = time.Time{}
			}
		}
		w.mu.Unlock()
		if curKey != "" || stillRunning || stillWaitingBg {
			runningCount++
		}
	}

	if len(jobs) == 0 {
		if runningCount > 0 || activitySeen {
			w.mu.Lock()
			if now.After(w.lastActivityAt) {
				w.lastActivityAt = now
			}
			w.mu.Unlock()
		}
		w.notifyActivity(runningCount > 0 && w.hasActiveSleepGuardSession(now))
		if w.notifier != nil && w.notifier.HasDeferredApprovals() {
			_ = w.dispatchAlert(func() {
				w.notifier.CheckDeferredApprovals()
			})
			if runningCount == 0 {
				runningCount = 1
			}
		}
		return runningCount
	}

	// 3. Pass 2: bounded concurrent FetchTrajectoryDetails (cap = 4)
	fetchJobDetails := func(job watcherDetailJob) (*proxy.TrajectoryDetails, error) {
		maxAge := job.detailMaxAge
		if maxAge <= 0 {
			maxAge = 250 * time.Millisecond
		}
		// 仅在稳态 RUNNING 且无后台任务/子代理/Swarm/待审批时允许走增量尾部拉取；
		// 状态切换（RUNNING->IDLE、IDLE->RUNNING）与所有终态判定始终走完整 FetchTrajectoryDetails。
		if job.status == "CASCADE_RUN_STATUS_RUNNING" &&
			job.prevStatus == "CASCADE_RUN_STATUS_RUNNING" &&
			!job.wasWaitingBg &&
			!job.hasSubagent &&
			!job.wasWaitingSwarm &&
			!job.summaryNotFullyIdle &&
			job.summaryBgTaskCount == 0 &&
			job.prevPendingApprovalKey == "" {
			return w.proxy.FetchTrajectoryDetailsForRunningWatcher(job.id, maxAge, job.status, job.steps)
		}
		return w.proxy.FetchTrajectoryDetails(job.id, maxAge)
	}
	results := make([]watcherDetailResult, len(jobs))
	if len(jobs) == 1 {
		d, fErr := fetchJobDetails(jobs[0])
		results[0] = watcherDetailResult{details: d, err: fErr}
	} else {
		sem := make(chan struct{}, watcherDetailFetchConcurrency)
		var wg sync.WaitGroup
		for idx := range jobs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				d, fErr := fetchJobDetails(jobs[i])
				results[i] = watcherDetailResult{details: d, err: fErr}
			}(idx)
		}
		wg.Wait()
	}

	// 4. Pass 3: evaluate state transitions & dispatch notifications
	for idx, job := range jobs {
		id := job.id
		status := job.status
		steps := job.steps
		title := job.title
		prev := job.prev
		details := results[idx].details
		fetchErr := results[idx].err

		nextWaitingBg := job.wasWaitingBg
		nextWaitingBgSince := job.waitingBgSince
		nextWaitingBgSig := job.waitingBgProgressSig
		nextWasWaitingSwarm := job.wasWaitingSwarm
		nextSwarmIdleSince := job.prevSwarmIdleSince
		nextSwarmLastModNano := job.prevSwarmLastModNano
		nextRetries := job.prevRetries
		nextPendingKey := job.prevPendingApprovalKey
		nextPendingSince := job.prevPendingApprovalSince
		nextCacheGuardCheckAt := job.lastCacheGuardCheckAt
		nextProgressAt := job.lastProgressAt
		nextProgressSig := job.lastProgressSig
		clearWaitingBg := func() {
			nextWaitingBg = false
			nextWaitingBgSince = time.Time{}
			nextWaitingBgSig = ""
			nextWasWaitingSwarm = false
			nextSwarmIdleSince = time.Time{}
		}
		progressSignals := CascadeProgressSignals{
			HasRunningSubagents: job.hasSubagent,
			SummaryNotFullyIdle: job.summaryNotFullyIdle,
			SummaryBgTaskCount:  job.summaryBgTaskCount,
			SwarmState:          job.swarmState,
		}
		evalCompletionHold := func(d *proxy.TrajectoryDetails) (bool, string) {
			if inProg, reason := IsCascadeInProgressWithSignals(d, progressSignals); inProg {
				nextSwarmIdleSince = time.Time{}
				nextSwarmLastModNano = swarmStateModNano(job.swarmState)
				if (job.swarmState != nil && job.swarmState.HasSwarm && job.swarmState.LiveWorkerCount > 0) || strings.Contains(reason, "swarm") {
					nextWasWaitingSwarm = true
				}
				return true, reason
			}
			if job.swarmState != nil && job.swarmState.LiveWorkerCount > 0 &&
				(job.wasWaitingSwarm || job.swarmState.IsRecentlyActive(now, swarmRecentActivityWindow)) {
				curModNano := swarmStateModNano(job.swarmState)
				if nextSwarmIdleSince.IsZero() || (curModNano > 0 && curModNano != job.prevSwarmLastModNano) {
					nextSwarmIdleSince = now
					nextSwarmLastModNano = curModNano
					nextWasWaitingSwarm = true
					return true, "waiting for swarm quiescence grace window"
				}
				if now.Sub(nextSwarmIdleSince) < w.effectiveSwarmIdleGrace() {
					nextWasWaitingSwarm = true
					return true, "within swarm quiescence grace window"
				}
			}
			nextSwarmIdleSince = time.Time{}
			nextWasWaitingSwarm = false
			return false, ""
		}
		setPending := func(key string) {
			nextPendingKey = key
			if key == "" {
				nextPendingSince = time.Time{}
			} else if key != job.prevPendingApprovalKey || nextPendingSince.IsZero() {
				nextPendingSince = now
			}
		}

		if status == "CASCADE_RUN_STATUS_RUNNING" {
			runningCount++
			clearWaitingBg()
			nextRetries = 0
			nextSwarmIdleSince = time.Time{}
			nextSwarmLastModNano = swarmStateModNano(job.swarmState)
			nextWasWaitingSwarm = job.swarmState != nil && job.swarmState.LiveWorkerCount > 0 &&
				(job.swarmState.IsActivelyWorking() || job.swarmState.IsRecentlyActive(now, swarmRecentActivityWindow))
			if fetchErr == nil && details != nil {
				curPendingKey := approvalKeyForDetails(details)
				if curPendingKey == "" && job.prevPendingApprovalKey != "" {
					if hasAlert {
						cid, dismissKey := id, job.prevPendingApprovalKey
						_ = w.dispatchAlert(func() {
							_ = w.notifier.NotifyDismissApproval(cid, dismissKey)
						})
					}
				}
				setPending(curPendingKey)
				if hasLive {
					w.dispatchLiveUpdate(details)
				}
				if hasAlert && now.After(job.cooldownUntil) {
					if hasActiveInteraction(details) {
						cid, dTitle, pi := id, details.Title, details.PendingInteraction
						pState := prev
						_ = w.dispatchAlert(func() {
							if nErr := w.notifier.NotifyAction(cid, dTitle, pi); nErr != nil {
								w.mu.Lock()
								pState.actionRetryAfter = time.Now().Add(actionNotifyCooldown)
								w.mu.Unlock()
							}
						})
					}
					if details.CanProceed && !details.ProceedDismissed {
						cid, dTitle, totalSteps := id, details.Title, details.TotalSteps
						pState := prev
						_ = w.dispatchAlert(func() {
							if nErr := w.notifier.NotifyProceed(cid, dTitle, totalSteps); nErr != nil {
								w.mu.Lock()
								pState.actionRetryAfter = time.Now().Add(actionNotifyCooldown)
								w.mu.Unlock()
							}
						})
					}
				}
				if hasCacheAudit &&
					strings.TrimSpace(details.ParentConversation) == "" &&
					(job.lastCacheGuardCheckAt.IsZero() || now.Sub(job.lastCacheGuardCheckAt) >= w.effectiveCacheGuardInterval()) {
					nextCacheGuardCheckAt = now
					if meter := w.proxy.FetchContextMeter(id); meter != nil {
						dTitle := details.Title
						if dTitle == "" || dTitle == MsgUntitledSession {
							dTitle = title
						}
						totalSteps := details.TotalSteps
						if totalSteps <= 0 {
							totalSteps = steps
						}
						obs := buildCacheMissObservation(
							id,
							dTitle,
							pickModelName(details, meter),
							"watcher",
							totalSteps,
							meter,
							now,
						)
						_ = w.dispatchAlert(func() {
							_ = w.notifier.ObserveCacheMiss(obs)
						})
					}
				}
				// Long-running stall detection (exempts subagents & approval waits; relaxes threshold during active background commands)
				if strings.TrimSpace(details.ParentConversation) == "" {
					curSig := progressSignatureForDetails(steps, details)
					resumedFromApproval := curPendingKey == "" && job.prevPendingApprovalKey != ""
					if hasActiveInteraction(details) || hasActiveProceed(details) || resumedFromApproval || nextProgressAt.IsZero() || curSig != nextProgressSig {
						nextProgressAt = now
						nextProgressSig = curSig
					} else if hasAlert && w.notifier.AlertPreferences().TaskStall {
						threshold := w.effectiveStallThreshold()
						if hasActiveBackgroundCommand(details.RunningTasks) || job.hasSubagent {
							threshold = w.effectiveStallBgThreshold()
						}
						if threshold > 0 {
							stalled := now.Sub(nextProgressAt)
							if stalled >= threshold {
								stalledMins := int(stalled.Minutes())
								if stalledMins < 1 {
									stalledMins = 1
								}
								cid := id
								dTitle := details.Title
								if dTitle == "" || dTitle == MsgUntitledSession {
									dTitle = title
								}
								totalSteps := details.TotalSteps
								if totalSteps <= 0 {
									totalSteps = steps
								}
								_ = w.dispatchAlert(func() {
									_ = w.notifier.NotifyStallAlert(cid, dTitle, stalledMins, totalSteps)
								})
							}
						}
					}
				}
			}
		} else {
			nextProgressAt = time.Time{}
			nextProgressSig = ""
			if job.prevStatus == "CASCADE_RUN_STATUS_RUNNING" && status != "CASCADE_RUN_STATUS_RUNNING" {
			// Transition: Running -> Finished / Waiting / Idle
			if fetchErr != nil || details == nil {
				nextRetries++
				if nextRetries <= 3 {
					slog.Warn(fmt.Sprintf("[Watcher] ⚠️ Session %s status transitioned from RUNNING to %s, but FetchTrajectoryDetails failed (retry %d/3)", id, status, nextRetries), "err", fetchErr)
					runningCount++
					w.mu.Lock()
					prev.fetchRetryCount = nextRetries
					prev.lastUpdated = now
					w.mu.Unlock()
					// Do not advance prev.lastStatus yet so we retry on the next tick!
					continue
				}
				slog.Warn(fmt.Sprintf("[Watcher] ⚠️ Session %s transition retries exhausted, notifying based on summary status (%s)", id, status))
				if isCanceledRunStatus(status) {
					cid, dTitle, st := id, title, steps
					enqueued := true
					if job.prevPendingApprovalKey != "" && hasAlert {
						dismissKey := job.prevPendingApprovalKey
						_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
					}
					if hasLive {
						if !w.dispatchAlert(func() { w.notifier.EmitLiveEnd(context.Background(), cid, dTitle, "CANCELLED", st) }) {
							enqueued = false
						}
					}
					if !enqueued {
						runningCount++
						continue
					}
				} else if steps > 0 {
					cid, dTitle, st := id, title, steps
					isFailed := status == "CASCADE_RUN_STATUS_FAILED" || status == "CASCADE_RUN_STATUS_ERROR"
					if !isFailed && (job.hasSubagent || (job.swarmState != nil && job.swarmState.IsActivelyWorking()) || job.summaryNotFullyIdle || job.summaryBgTaskCount > 0) {
						if job.prevPendingApprovalKey != "" && hasAlert {
							dismissKey := job.prevPendingApprovalKey
							_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
						}
						nextWaitingBg = true
						nextWasWaitingSwarm = job.swarmState != nil && job.swarmState.LiveWorkerCount > 0
						nextSwarmIdleSince = time.Time{}
						nextSwarmLastModNano = swarmStateModNano(job.swarmState)
						runningCount++
						nextRetries = 0
					} else {
						enqueued := true
						if hasAlert {
							dismissKey := job.prevPendingApprovalKey
							if isFailed {
								if !w.dispatchAlert(func() {
									if dismissKey != "" {
										_ = w.notifier.NotifyDismissApproval(cid, dismissKey)
									}
									_ = w.notifier.NotifyFailed(cid, dTitle, st)
								}) {
									enqueued = false
								}
							} else if !w.dispatchAlert(func() {
								if dismissKey != "" {
									_ = w.notifier.NotifyDismissApproval(cid, dismissKey)
								}
								_ = w.notifier.NotifyCompleted(cid, dTitle, st)
							}) {
								enqueued = false
							}
						}
						if hasLive {
							finalState := "COMPLETED"
							if isFailed {
								finalState = "FAILED"
							}
							if !w.dispatchAlert(func() { w.notifier.EmitLiveEnd(context.Background(), cid, dTitle, finalState, st) }) {
								enqueued = false
							}
						}
						if !enqueued {
							runningCount++
							continue
						}
						nextWaitingBg = false
						nextWasWaitingSwarm = false
						nextSwarmIdleSince = time.Time{}
					}
				} else if job.prevPendingApprovalKey != "" && hasAlert {
					cid, dismissKey := id, job.prevPendingApprovalKey
					_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
				}
				setPending("")
				nextRetries = 0
			} else {
				nextRetries = 0
				enqueued := true
				isChild := isChildSubagentDetails(details)
				if isCanceledRunStatus(status) || isCanceledRunStatus(details.Status) {
					if job.prevPendingApprovalKey != "" && hasAlert {
						cid, dismissKey := id, job.prevPendingApprovalKey
						_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
					}
					setPending("")
					nextWaitingBg = false
					nextWasWaitingSwarm = false
					nextSwarmIdleSince = time.Time{}
					if hasLive && !isChild {
						cid, dTitle, totalSteps := id, details.Title, details.TotalSteps
						if totalSteps <= 0 {
							totalSteps = steps
						}
						if !w.dispatchAlert(func() { w.notifier.EmitLiveEnd(context.Background(), cid, dTitle, "CANCELLED", totalSteps) }) {
							enqueued = false
						}
					}
				} else if hasActiveInteraction(details) {
					setPending(approvalKeyForDetails(details))
					cid, dTitle, pi := id, details.Title, details.PendingInteraction
					if hasAlert && !w.dispatchAlert(func() { _ = w.notifier.NotifyAction(cid, dTitle, pi) }) {
						enqueued = false
					}
					if hasLive {
						w.dispatchLiveUpdate(details)
					}
				} else if hasActiveProceed(details) {
					setPending(approvalKeyForDetails(details))
					cid, dTitle, totalSteps := id, details.Title, details.TotalSteps
					if hasAlert && !w.dispatchAlert(func() { _ = w.notifier.NotifyProceed(cid, dTitle, totalSteps) }) {
						enqueued = false
					}
					if hasLive {
						w.dispatchLiveUpdate(details)
					}
				} else if hasActiveError(details) && details.TotalSteps > 0 {
					dismissKey := job.prevPendingApprovalKey
					setPending("")
					nextWaitingBg = false
					nextWasWaitingSwarm = false
					nextSwarmIdleSince = time.Time{}
					if !isChild {
						cid, dTitle, totalSteps := id, details.Title, details.TotalSteps
						if hasAlert && !w.dispatchAlert(func() {
							if dismissKey != "" {
								_ = w.notifier.NotifyDismissApproval(cid, dismissKey)
							}
							_ = w.notifier.NotifyFailed(cid, dTitle, totalSteps)
						}) {
							enqueued = false
						}
						if hasLive {
							if !w.dispatchAlert(func() { w.notifier.EmitLiveEnd(context.Background(), cid, dTitle, "FAILED", totalSteps) }) {
								enqueued = false
							}
						}
					} else if dismissKey != "" && hasAlert {
						cid := id
						_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
					}
				} else if (details.Status == "CASCADE_RUN_STATUS_COMPLETED" || details.Status == "CASCADE_RUN_STATUS_IDLE") && details.TotalSteps > 0 {
					inProgress, holdReason := evalCompletionHold(details)
					if inProgress {
						slog.Debug(fmt.Sprintf("[Watcher] ⏳ 抑制会话 %s 中间完成推送: %s", shortID(id), holdReason))
						if job.prevPendingApprovalKey != "" {
							if hasAlert {
								cid, dismissKey := id, job.prevPendingApprovalKey
								_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
							}
							setPending("")
						}
						nextWaitingBg = true
						nextWaitingBgSince = now
						nextWaitingBgSig = progressSignatureForDetails(steps, details)
						runningCount++
						if hasLive {
							w.dispatchLiveUpdate(details)
						}
					} else {
						dismissKey := job.prevPendingApprovalKey
						setPending("")
						clearWaitingBg()
						if !isChild {
							cid, dTitle, totalSteps := id, details.Title, details.TotalSteps
							if hasAlert && !w.dispatchAlert(func() {
								if dismissKey != "" {
									_ = w.notifier.NotifyDismissApproval(cid, dismissKey)
								}
								_ = w.notifier.NotifyCompleted(cid, dTitle, totalSteps)
							}) {
								enqueued = false
							}
							if hasLive {
								if !w.dispatchAlert(func() { w.notifier.EmitLiveEnd(context.Background(), cid, dTitle, "COMPLETED", totalSteps) }) {
									enqueued = false
								}
							}
						} else if dismissKey != "" && hasAlert {
							cid := id
							_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
						}
					}
				} else if job.prevPendingApprovalKey != "" {
					if hasAlert {
						cid, dismissKey := id, job.prevPendingApprovalKey
						_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
					}
					setPending("")
				}
				if !enqueued {
					// Queue full: retain RUNNING state so next tick retries instead of dropping terminal alert.
					runningCount++
					continue
				}
			}
		} else if job.wasWaitingBg {
			// Session was waiting for background task, Swarm collaboration, or transitional step to finish while in IDLE
			emitLiveEndIfActive := func(dTitle string, totalSteps int) {
				if !hasLive {
					return
				}
				la := w.notifier.LiveActivity()
				w.notifier.mu.RLock()
				hasHubLiveEnd := w.notifier.hubLiveEnd != nil
				w.notifier.mu.RUnlock()
				if (la != nil && la.IsActive()) || hasHubLiveEnd {
					cid := id
					if dTitle == "" || dTitle == MsgUntitledSession {
						dTitle = title
					}
					if totalSteps <= 0 {
						totalSteps = steps
					}
					_ = w.dispatchAlert(func() {
						w.notifier.EmitLiveEnd(context.Background(), cid, dTitle, "COMPLETED", totalSteps)
					})
				}
			}
			if fetchErr == nil && details != nil {
				inProgress, reason := evalCompletionHold(details)
				if !inProgress {
					enqueued := true
					isChild := isChildSubagentDetails(details)
					slog.Info(fmt.Sprintf("[Watcher] ✅ 会话 %s 后台任务已完成", shortID(id)))
					if isCanceledRunStatus(status) || isCanceledRunStatus(details.Status) {
						if job.prevPendingApprovalKey != "" && hasAlert {
							cid, dismissKey := id, job.prevPendingApprovalKey
							_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
						}
						setPending("")
						if hasLive && !isChild {
							cid, dTitle, totalSteps := id, details.Title, details.TotalSteps
							if totalSteps <= 0 {
								totalSteps = steps
							}
							if !w.dispatchAlert(func() { w.notifier.EmitLiveEnd(context.Background(), cid, dTitle, "CANCELLED", totalSteps) }) {
								enqueued = false
							}
						}
					} else if hasActiveInteraction(details) {
						setPending(approvalKeyForDetails(details))
						cid, dTitle, pi := id, details.Title, details.PendingInteraction
						if hasAlert && !w.dispatchAlert(func() { _ = w.notifier.NotifyAction(cid, dTitle, pi) }) {
							enqueued = false
						}
						if hasLive {
							w.dispatchLiveUpdate(details)
						}
					} else if hasActiveProceed(details) {
						setPending(approvalKeyForDetails(details))
						cid, dTitle, totalSteps := id, details.Title, details.TotalSteps
						if hasAlert && !w.dispatchAlert(func() { _ = w.notifier.NotifyProceed(cid, dTitle, totalSteps) }) {
							enqueued = false
						}
						if hasLive {
							w.dispatchLiveUpdate(details)
						}
					} else if hasActiveError(details) && details.TotalSteps > 0 {
						dismissKey := job.prevPendingApprovalKey
						setPending("")
						if !isChild {
							cid, dTitle, totalSteps := id, details.Title, details.TotalSteps
							if hasAlert && !w.dispatchAlert(func() {
								if dismissKey != "" {
									_ = w.notifier.NotifyDismissApproval(cid, dismissKey)
								}
								_ = w.notifier.NotifyFailed(cid, dTitle, totalSteps)
							}) {
								enqueued = false
							}
							if hasLive {
								if !w.dispatchAlert(func() { w.notifier.EmitLiveEnd(context.Background(), cid, dTitle, "FAILED", totalSteps) }) {
									enqueued = false
								}
							}
						} else if dismissKey != "" && hasAlert {
							cid := id
							_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
						}
					} else if details.TotalSteps > 0 {
						dismissKey := job.prevPendingApprovalKey
						setPending("")
						if !isChild {
							cid, dTitle, totalSteps := id, details.Title, details.TotalSteps
							if hasAlert && !w.dispatchAlert(func() {
								if dismissKey != "" {
									_ = w.notifier.NotifyDismissApproval(cid, dismissKey)
								}
								_ = w.notifier.NotifyCompleted(cid, dTitle, totalSteps)
							}) {
								enqueued = false
							}
							if hasLive {
								if !w.dispatchAlert(func() { w.notifier.EmitLiveEnd(context.Background(), cid, dTitle, "COMPLETED", totalSteps) }) {
									enqueued = false
								}
							}
						} else if dismissKey != "" && hasAlert {
							cid := id
							_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
						}
					} else if job.prevPendingApprovalKey != "" {
						if hasAlert {
							cid, dismissKey := id, job.prevPendingApprovalKey
							_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
						}
						setPending("")
					}
					if !enqueued {
						runningCount++
						continue
					}
					clearWaitingBg()
				} else {
					if job.prevPendingApprovalKey != "" && approvalKeyForDetails(details) == "" {
						if hasAlert {
							cid, dismissKey := id, job.prevPendingApprovalKey
							_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
						}
						setPending("")
					}
					curBgSig := progressSignatureForDetails(steps, details)
					curSwarmModNano := swarmStateModNano(job.swarmState)
					swarmAdvanced := curSwarmModNano > 0 && curSwarmModNano != job.prevSwarmLastModNano
					if nextWaitingBgSince.IsZero() || steps > job.prevSteps || swarmAdvanced || (nextWaitingBgSig != "" && curBgSig != nextWaitingBgSig) {
						nextWaitingBgSince = now
						nextWaitingBgSig = curBgSig
					} else if nextWaitingBgSig == "" {
						nextWaitingBgSig = curBgSig
					}

					hasActiveStep, _ := hasActiveCurrentTurnStep(details.Steps)
					hasConcreteActivity := proxy.HasActiveNonDaemonTasks(details.RunningTasks) ||
						job.hasSubagent ||
						hasActiveStep ||
						(job.swarmState != nil && job.swarmState.IsActivelyWorking()) ||
						job.summaryNotFullyIdle ||
						job.summaryBgTaskCount > 0
					waitLimit := w.effectiveBgWaitMaxTTL()
					waitKind := "max"
					if !hasConcreteActivity {
						waitLimit = w.effectiveBgTextWaitTTL()
						waitKind = "heuristic"
					}
					stalled := now.Sub(nextWaitingBgSince)
					if waitLimit > 0 && stalled >= waitLimit {
						slog.Info(fmt.Sprintf("[Watcher] ⏱️ 会话 %s 后台等待超时退出 (%s, 无进展 %s, 原因: %s)", shortID(id), waitKind, stalled.Round(time.Second), reason))
						clearWaitingBg()
						emitLiveEndIfActive(details.Title, details.TotalSteps)
					} else {
						runningCount++ // Still waiting, keep scan frequency fast (1500ms)
						if hasLive {
							w.dispatchLiveUpdate(details)
						}
					}
				}
			} else {
				// Bound background-wait trajectory fetch failures so a permanently unreadable
				// session cannot wedge waitingForBackground=true and IdleSince()=false forever.
				nextRetries++
				if nextRetries <= 3 {
					w.mu.Lock()
					if st, ok := w.knownSessions[id]; ok && st == job.prev {
						st.fetchRetryCount = nextRetries
					}
					w.mu.Unlock()
					runningCount++
					continue
				}
				slog.Warn(fmt.Sprintf("[Watcher] ⚠️ Session %s background-wait fetch retries exhausted, clearing background wait", shortID(id)))
				if job.prevPendingApprovalKey != "" && hasAlert {
					cid, dismissKey := id, job.prevPendingApprovalKey
					_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
				}
				setPending("")
				nextWaitingBg = false
				nextWasWaitingSwarm = false
				nextSwarmIdleSince = time.Time{}
				nextRetries = 0
			}
		} else if job.prevPendingApprovalKey != "" {
			// Session was idle/waiting with a tracked approval; detect external resolution (e.g., rejected/cancelled on desktop).
			if fetchErr == nil && details != nil {
				curPendingKey := approvalKeyForDetails(details)
				if curPendingKey == "" {
					if hasAlert {
						cid, dismissKey := id, job.prevPendingApprovalKey
						_ = w.dispatchAlert(func() { _ = w.notifier.NotifyDismissApproval(cid, dismissKey) })
					}
					if hasLive {
						if inProg, _ := IsCascadeInProgressWithSignals(details, progressSignals); inProg {
							w.dispatchLiveUpdate(details)
						} else if la := w.notifier.LiveActivity(); la != nil && la.HasStateForCascade(id) {
							finalStatus := "COMPLETED"
							if hasActiveError(details) {
								finalStatus = "FAILED"
							} else if isCanceledRunStatus(status) || isCanceledRunStatus(details.Status) {
								finalStatus = "CANCELLED"
							}
							cid, dTitle, st := id, details.Title, details.TotalSteps
							_ = w.dispatchAlert(func() { la.EndSession(context.Background(), cid, dTitle, finalStatus, st) })
						}
					}
					setPending("")
				} else if curPendingKey != job.prevPendingApprovalKey {
					setPending(curPendingKey)
					if hasLive {
						w.dispatchLiveUpdate(details)
					}
					if hasAlert && now.After(job.cooldownUntil) {
						if hasActiveInteraction(details) {
							cid, dTitle, pi := id, details.Title, details.PendingInteraction
							_ = w.dispatchAlert(func() { _ = w.notifier.NotifyAction(cid, dTitle, pi) })
						} else if hasActiveProceed(details) {
							cid, dTitle, st := id, details.Title, details.TotalSteps
							_ = w.dispatchAlert(func() { _ = w.notifier.NotifyProceed(cid, dTitle, st) })
						}
					}
				}
			}
		} else if job.hasSubagent {
			// Parent/coordinator is IDLE while a Swarm worker or subagent woke up and is actively running.
			nextWaitingBg = true
			if job.swarmState != nil && job.swarmState.HasSwarm && job.swarmState.LiveWorkerCount > 0 {
				nextWasWaitingSwarm = true
				nextSwarmIdleSince = time.Time{}
				nextSwarmLastModNano = swarmStateModNano(job.swarmState)
			}
			runningCount++
			if fetchErr == nil && details != nil {
				if hasLive {
					w.dispatchLiveUpdate(details)
				}
				curPendingKey := approvalKeyForDetails(details)
				if curPendingKey != "" && curPendingKey != job.prevPendingApprovalKey {
					setPending(curPendingKey)
					if hasAlert && now.After(job.cooldownUntil) {
						if hasActiveInteraction(details) {
							cid, dTitle, pi := id, details.Title, details.PendingInteraction
							_ = w.dispatchAlert(func() { _ = w.notifier.NotifyAction(cid, dTitle, pi) })
						} else if hasActiveProceed(details) {
							cid, dTitle, st := id, details.Title, details.TotalSteps
							_ = w.dispatchAlert(func() { _ = w.notifier.NotifyProceed(cid, dTitle, st) })
						}
					}
				}
			}
		}
			if !nextWaitingBg && nextPendingKey == "" {
				if aud := w.notifier.CacheMissAuditor(); aud != nil && aud.HasOngoingEpisode(id) {
					cid := id
					finalStatus := status
					finalSteps := steps
					if fetchErr == nil && details != nil {
						if details.Status != "" {
							finalStatus = details.Status
						}
						if details.TotalSteps > finalSteps {
							finalSteps = details.TotalSteps
						}
					}
					ts := now
					_ = w.dispatchAlert(func() {
						w.notifier.FinalizeCacheMissSession(cid, finalStatus, finalSteps, ts)
					})
				}
			}
		}

		w.mu.Lock()
		if !job.existed || prev.lastStatus != status || prev.lastSteps != steps || status == "CASCADE_RUN_STATUS_RUNNING" || nextWaitingBg || prev.waitingForBackground != nextWaitingBg {
			prev.lastUpdated = now
		}
		prev.waitingForBackground = nextWaitingBg
		prev.waitingBgSince = nextWaitingBgSince
		prev.waitingBgProgressSig = nextWaitingBgSig
		prev.wasWaitingSwarm = nextWasWaitingSwarm
		prev.swarmIdleSince = nextSwarmIdleSince
		prev.swarmLastModNano = nextSwarmLastModNano
		prev.pendingApprovalKey = nextPendingKey
		prev.pendingApprovalSince = nextPendingSince
		prev.fetchRetryCount = nextRetries
		prev.lastCacheGuardCheckAt = nextCacheGuardCheckAt
		prev.lastProgressAt = nextProgressAt
		prev.lastProgressSig = nextProgressSig
		if fetchErr == nil && details != nil {
			prev.lastDetailFetchAt = now
			prev.lastSummaryNotFullyIdle = job.summaryNotFullyIdle
			prev.lastSummaryBgTaskCount = job.summaryBgTaskCount
		}
		prev.lastStatus = status
		prev.lastSteps = steps
		if title != "" && title != MsgUntitledSession {
			prev.title = title
		}
		w.mu.Unlock()
	}

	if runningCount > 0 || activitySeen {
		w.mu.Lock()
		if now.After(w.lastActivityAt) {
			w.lastActivityAt = now
		}
		w.mu.Unlock()
	}
	w.notifyActivity(runningCount > 0 && w.hasActiveSleepGuardSession(now))

	if w.notifier != nil && w.notifier.HasDeferredApprovals() {
		_ = w.dispatchAlert(func() {
			w.notifier.CheckDeferredApprovals()
		})
		if runningCount == 0 {
			runningCount = 1
		}
	}

	return runningCount
}

func swarmStateModNano(sw *proxy.SwarmActivityState) int64 {
	if sw == nil || sw.LatestActivityTime.IsZero() {
		return 0
	}
	return sw.LatestActivityTime.UnixNano()
}

func extractWatcherTitle(s proxy.WatcherSummary) string {
	if s.Title != "" {
		if clean := proxy.SanitizeTitle(s.Title); clean != "" {
			return clean
		}
	}
	if s.Summary != "" {
		if clean := proxy.SanitizeTitle(s.Summary); clean != "" {
			return clean
		}
	}
	return ""
}

// cleanupKnownSessions enforces a soft cap on tracked sessions to prevent unbounded memory growth.
// Only evicts sessions that are non-running AND have been in a terminal state for over 24 hours.
func (w *Watcher) cleanupKnownSessions() {
	w.mu.Lock()
	defer w.mu.Unlock()

	const maxTrackedSessions = 300
	const staleAge = 24 * time.Hour
	now := w.now()

	// Clear expired pendingApprovalKey markers past pendingApprovalPollTTL so abandoned sessions
	// with stale pending approvals do not stay pinned in memory indefinitely.
	for _, s := range w.knownSessions {
		if s.pendingApprovalKey != "" && !s.pendingApprovalSince.IsZero() && now.Sub(s.pendingApprovalSince) > pendingApprovalPollTTL {
			s.pendingApprovalKey = ""
			s.pendingApprovalSince = time.Time{}
		}
	}

	if len(w.knownSessions) <= maxTrackedSessions {
		return
	}

	// Evict completed/non-running sessions that have been stale for over 24 hours
	for id, s := range w.knownSessions {
		if s.lastStatus != "CASCADE_RUN_STATUS_RUNNING" && !s.waitingForBackground && s.pendingApprovalKey == "" && now.Sub(s.lastUpdated) > staleAge {
			delete(w.knownSessions, id)
			if len(w.knownSessions) <= maxTrackedSessions {
				break
			}
		}
	}
}

// TrackedSessionsCount returns the number of currently monitored sessions.
func (w *Watcher) TrackedSessionsCount() int {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return len(w.knownSessions)
}

func shortID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) <= 12 {
		return id
	}
	return id[:8] + "..."
}

func isCanceledRunStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "CASCADE_RUN_STATUS_CANCELED", "CASCADE_RUN_STATUS_CANCELLED", "CANCELED", "CANCELLED":
		return true
	default:
		return false
	}
}

func isChildSubagentDetails(details *proxy.TrajectoryDetails) bool {
	return details != nil && strings.TrimSpace(details.ParentConversation) != ""
}
