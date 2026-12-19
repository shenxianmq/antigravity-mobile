import Foundation
import SwiftUI
import UIKit

extension ChatViewModel {
    @MainActor
    public func beginSmartRouteTriage(
        text: String,
        images: [Data],
        files: [DraftFile],
        slashes: [SlashCommandOption],
        contextItems: [ContextMentionItem]
    ) {
        guard let url = settings.serverURL else { return }
        let capturedPerm = self.localDraftPermissionMode
        let submission = SmartRoutePendingSubmission(
            text: text,
            images: images,
            files: files,
            slashes: slashes,
            contextItems: contextItems,
            permissionMode: capturedPerm,
            model: self.activeModel,
            clientMessageId: UUID().uuidString
        )

        smartRouteState.routeTask?.cancel()
        smartRouteState.countdownTask?.cancel()
        smartRouteState.epoch &+= 1
        let myEpoch = smartRouteState.epoch

        smartRouteState.pendingSubmission = submission
        smartRouteState.routeId = ""
        smartRouteState.visibilityPaused = false
        smartRouteState.candidates = []
        smartRouteState.showAllWorkspaces = false
        smartRouteState.workspaceSearchQuery = ""
        smartRouteState.phase = .analyzing
        self.errorMessage = nil

        // Temporarily clear visible composer inputs while keeping lossless copy in pendingSubmission
        self.inputText = ""
        self.selectedImageData = []
        self.selectedFiles = []
        self.selectedSlashCommands = []
        self.selectedContextItems = []

        var hints: [SmartRouteAttachmentHintPayload] = []
        for idx in images.indices {
            hints.append(SmartRouteAttachmentHintPayload(name: "image_\(idx + 1).jpg", mimeType: "image/jpeg"))
        }
        for file in files {
            hints.append(SmartRouteAttachmentHintPayload(name: file.name, mimeType: file.mimeType ?? "application/octet-stream"))
        }
        let preferredLang = Locale.preferredLanguages.first

        smartRouteState.routeTask = Task { @MainActor [weak self] in
            guard let self else { return }
            do {
                let resp = try await self.apiClient.smartRoute(
                    prompt: text,
                    attachments: hints,
                    lang: preferredLang,
                    baseURL: url
                )
                guard !Task.isCancelled, self.smartRouteState.epoch == myEpoch else { return }
                self.smartRouteState.routeId = resp.routeId ?? ""
                let cands = resp.candidates ?? []
                if let wsList = resp.workspaces, !wsList.isEmpty {
                    self.smartRouteState.workspaces = wsList
                } else {
                    self.populateFallbackSmartRouteWorkspaces()
                }
                if cands.isEmpty {
                    self.smartRouteState.phase = .manualPick
                    return
                }
                self.smartRouteState.candidates = cands
                let isAuto3s = resp.mode == "auto_3s"
                let rawSec = resp.countdownSec ?? (isAuto3s ? 2 : 5)
                if !self.smartRouteState.isViewVisible {
                    // User switched away or backgrounded while routing: stay paused safely instead of jumping unseen.
                    self.smartRouteState.countdownTask?.cancel()
                    self.smartRouteState.countdownTask = nil
                    self.smartRouteState.phase = .paused
                    self.smartRouteState.visibilityPaused = false
                    return
                }
                if isAuto3s && rawSec < 0, let top = cands.first {
                    self.smartRouteState.routeTask = nil
                    Task { @MainActor [weak self] in
                        guard let self, self.smartRouteState.epoch == myEpoch else { return }
                        await self.commitSmartRouteCandidate(top, outcome: "auto")
                    }
                    return
                }
                if rawSec <= 0 {
                    self.smartRouteState.countdownTask?.cancel()
                    self.smartRouteState.countdownTask = nil
                    self.smartRouteState.phase = .paused
                    return
                }
                self.startSmartRouteCountdown(isAuto3s: isAuto3s, seconds: Double(rawSec), expectedEpoch: myEpoch)
            } catch is CancellationError {
                return
            } catch {
                guard !Task.isCancelled, self.smartRouteState.epoch == myEpoch else { return }
                self.populateFallbackSmartRouteWorkspaces()
                self.smartRouteState.phase = .manualPick
            }
        }
    }

    @MainActor
    public func populateFallbackSmartRouteWorkspaces() {
        var list: [SmartRouteWorkspaceOptionItem] = [
            SmartRouteWorkspaceOptionItem(
                projectId: "outside-of-project",
                workspaceUri: "",
                name: String(localized: "新建独立会话"),
                path: nil,
                isStandalone: true,
                cloud: false,
                backend: nil,
                lastActiveTime: nil
            )
        ]
        for proj in ProjectCacheManager.shared.loadProjects() where !proj.isPureChat && !proj.isSmartRoute {
            list.append(
                SmartRouteWorkspaceOptionItem(
                    projectId: proj.rawId,
                    workspaceUri: proj.uri,
                    name: proj.displayName,
                    path: proj.path,
                    isStandalone: false,
                    cloud: proj.isCloud,
                    backend: proj.backend,
                    lastActiveTime: nil
                )
            )
        }
        smartRouteState.workspaces = list
    }

    @MainActor
    public func setSmartRouteViewVisible(_ visible: Bool) {
        smartRouteState.isViewVisible = visible
        if !visible {
            // Freeze countdown when user switches away or app backgrounds so it never auto-commits unseen.
            if smartRouteState.phase == .autoCountdown3s || smartRouteState.phase == .disambiguating10s {
                smartRouteState.countdownTask?.cancel()
                smartRouteState.countdownTask = nil
                smartRouteState.visibilityPaused = true
            }
            return
        }
        if smartRouteState.visibilityPaused && (smartRouteState.phase == .autoCountdown3s || smartRouteState.phase == .disambiguating10s) {
            smartRouteState.visibilityPaused = false
            let isAuto3s = smartRouteState.phase == .autoCountdown3s
            let grace = isAuto3s ? 1.6 : 2.5
            let total = max(grace, smartRouteState.countdownTotalSeconds)
            let resume = min(total, max(smartRouteState.countdownRemainingSeconds, grace))
            startSmartRouteCountdown(isAuto3s: isAuto3s, seconds: total, expectedEpoch: smartRouteState.epoch, overrideRemaining: resume)
        }
    }

    @MainActor
    private func startSmartRouteCountdown(isAuto3s: Bool, seconds: Double, expectedEpoch: UInt64, overrideRemaining: Double? = nil) {
        smartRouteState.countdownTask?.cancel()
        smartRouteState.phase = isAuto3s ? .autoCountdown3s : .disambiguating10s
        smartRouteState.countdownTotalSeconds = seconds
        let initialRem = min(seconds, max(0.5, overrideRemaining ?? seconds))
        smartRouteState.countdownRemainingSeconds = initialRem
        if !smartRouteState.isViewVisible {
            smartRouteState.visibilityPaused = true
            return
        }
        smartRouteState.visibilityPaused = false
        let deadline = Date().addingTimeInterval(initialRem)
        UIImpactFeedbackGenerator(style: .light).impactOccurred()

        smartRouteState.countdownTask = Task { @MainActor [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(nanoseconds: 80_000_000)
                guard let self, !Task.isCancelled, self.smartRouteState.epoch == expectedEpoch else { return }
                guard self.smartRouteState.phase == .autoCountdown3s || self.smartRouteState.phase == .disambiguating10s else { return }
                if !self.smartRouteState.isViewVisible {
                    self.smartRouteState.visibilityPaused = true
                    return
                }
                let rem = max(0, deadline.timeIntervalSinceNow)
                self.smartRouteState.countdownRemainingSeconds = rem
                if rem <= 0 {
                    if let top = self.smartRouteState.candidates.first {
                        self.smartRouteState.countdownTask = nil
                        Task { @MainActor [weak self] in
                            guard let self, self.smartRouteState.epoch == expectedEpoch else { return }
                            await self.commitSmartRouteCandidate(top, outcome: "auto")
                        }
                    }
                    return
                }
            }
        }
    }

    @MainActor
    public func pauseSmartRouteCountdown(expandWorkspaces: Bool = false) {
        smartRouteState.countdownTask?.cancel()
        smartRouteState.countdownTask = nil
        if smartRouteState.phase == .autoCountdown3s || smartRouteState.phase == .disambiguating10s {
            smartRouteState.phase = .paused
        }
        if expandWorkspaces {
            if smartRouteState.workspaces.isEmpty {
                populateFallbackSmartRouteWorkspaces()
            }
            smartRouteState.showAllWorkspaces = true
        }
    }

    @MainActor
    public func switchSmartRouteToManualPick() {
        smartRouteState.epoch &+= 1
        smartRouteState.routeTask?.cancel()
        smartRouteState.routeTask = nil
        smartRouteState.countdownTask?.cancel()
        smartRouteState.countdownTask = nil
        if smartRouteState.workspaces.isEmpty {
            populateFallbackSmartRouteWorkspaces()
        }
        smartRouteState.phase = .manualPick
    }

    @MainActor
    public func cancelSmartRouteToEdit() {
        let cancelRouteId = smartRouteState.routeId
        if !cancelRouteId.isEmpty, smartRouteState.phase != .idle, smartRouteState.phase != .committing, smartRouteState.phase != .transitioning, let url = settings.serverURL {
            Task {
                await apiClient.recordSmartRouteHistoryOutcome(
                    SmartRouteHistoryOutcomePayload(routeId: cancelRouteId, status: "cancelled", outcome: "cancelled"),
                    baseURL: url
                )
            }
        }
        smartRouteState.epoch &+= 1
        smartRouteState.routeId = ""
        smartRouteState.visibilityPaused = false
        smartRouteState.routeTask?.cancel()
        smartRouteState.routeTask = nil
        smartRouteState.countdownTask?.cancel()
        smartRouteState.countdownTask = nil

        let pending = smartRouteState.pendingSubmission
        smartRouteState.pendingSubmission = nil
        smartRouteState.candidates = []
        smartRouteState.showAllWorkspaces = false
        smartRouteState.workspaceSearchQuery = ""
        smartRouteState.phase = .idle

        if let pending {
            self.inputText = pending.text
            self.selectedImageData = pending.images
            self.selectedFiles = pending.files
            self.selectedSlashCommands = pending.slashes
            self.selectedContextItems = pending.contextItems
            self.localDraftPermissionMode = pending.permissionMode
        }
        UIImpactFeedbackGenerator(style: .light).impactOccurred()
    }

    @MainActor
    public func commitSmartRouteWorkspaceOption(_ option: SmartRouteWorkspaceOptionItem) async {
        let isStandalone = option.isStandalone == true || ((option.workspaceUri ?? "").isEmpty && (option.projectId == nil || option.projectId == "" || option.projectId == "outside-of-project"))
        let cand = SmartRouteCandidateItem(
            id: option.id,
            action: isStandalone ? "create_standalone" : "create_in_workspace",
            projectId: isStandalone ? "outside-of-project" : option.projectId,
            workspaceUri: isStandalone ? "" : option.workspaceUri,
            workspaceName: option.name,
            workspacePath: option.path,
            targetCascadeId: nil,
            targetTitle: nil,
            lastActiveTime: option.lastActiveTime,
            cloud: option.cloud,
            backend: option.backend,
            confidence: 1.0,
            confidenceLevel: "high",
            reason: nil
        )
        await commitSmartRouteCandidate(cand, outcome: "manual_workspace")
    }

    @MainActor
    public func commitSmartRouteContinueAsNewInWorkspace(_ candidate: SmartRouteCandidateItem) async {
        let isStandalone = (candidate.workspaceUri ?? "").isEmpty && (candidate.projectId == nil || candidate.projectId == "" || candidate.projectId == "outside-of-project")
        let converted = SmartRouteCandidateItem(
            id: "\(candidate.id)_new",
            action: isStandalone ? "create_standalone" : "create_in_workspace",
            projectId: isStandalone ? "outside-of-project" : candidate.projectId,
            workspaceUri: isStandalone ? "" : candidate.workspaceUri,
            workspaceName: candidate.workspaceName,
            workspacePath: candidate.workspacePath,
            targetCascadeId: nil,
            targetTitle: nil,
            lastActiveTime: candidate.lastActiveTime,
            cloud: candidate.cloud,
            backend: candidate.backend,
            confidence: candidate.confidence,
            confidenceLevel: candidate.confidenceLevel,
            reason: String(localized: "改为在该工作区新建对话")
        )
        await commitSmartRouteCandidate(converted)
    }

    @MainActor
    public func commitSmartRouteCandidate(_ candidate: SmartRouteCandidateItem, outcome: String = "manual") async {
        // Atomic state lock: prevents duplicate commits when 0ms countdown races with "Open Now" tap.
        guard smartRouteState.phase != .committing && smartRouteState.phase != .transitioning else { return }
        guard let pending = smartRouteState.pendingSubmission, let url = settings.serverURL else { return }

        let committedRouteId = smartRouteState.routeId
        smartRouteState.countdownTask?.cancel()
        smartRouteState.countdownTask = nil
        smartRouteState.routeTask?.cancel()
        smartRouteState.routeTask = nil
        smartRouteState.visibilityPaused = false
        smartRouteState.phase = .committing
        let myEpoch = smartRouteState.epoch

        if candidate.isContinue, let targetCid = candidate.targetCascadeId, !targetCid.isEmpty {
            do {
                let originDraftKey = self.draftKey
                let originScopeKey = RoamingDraftSyncManager.scopeKey(forLocalKey: originDraftKey)
                if let perm = pending.permissionMode, !perm.isEmpty {
                    _ = try await apiClient.updateCascadePermissionPreset(
                        cascadeId: targetCid,
                        mode: perm,
                        baseURL: url
                    )
                    self.localDraftPermissionMode = nil
                }

                let resolvedSend = await RoamingDraftSyncManager.shared.resolveSendAttachments(
                    localKey: originDraftKey,
                    text: pending.text,
                    images: pending.images,
                    files: pending.files,
                    baseURL: url
                )
                let cleanSlashes = pending.slashes.map { $0.name.trimmingCharacters(in: .whitespacesAndNewlines) }.filter { !$0.isEmpty }
                let bodyText = AttachmentRules.appendBlock(to: pending.text, files: pending.files)

                try await apiClient.sendMessage(
                    cascadeId: targetCid,
                    text: bodyText,
                    model: pending.model,
                    images: resolvedSend.inlineImages.isEmpty ? nil : resolvedSend.inlineImages,
                    cascadeConfigRaw: self.cascadeConfigRaw,
                    clientMessageId: pending.clientMessageId,
                    attachmentIds: resolvedSend.attachmentIds.isEmpty ? nil : resolvedSend.attachmentIds,
                    mediaAttachmentIds: resolvedSend.mediaAttachmentIds.isEmpty ? nil : resolvedSend.mediaAttachmentIds,
                    slashCommands: cleanSlashes.isEmpty ? nil : cleanSlashes,
                    contextItems: pending.contextItems.isEmpty ? nil : pending.contextItems,
                    draftScopeKey: originScopeKey,
                    useCloudDraft: false,
                    draftRev: nil,
                    baseURL: url
                )

                guard smartRouteState.epoch == myEpoch else { return }

                // Purge smart draft session cleanly so zero ghost draft remains
                var keysToPurge = Set<String>()
                if !originDraftKey.isEmpty { keysToPurge.insert(originDraftKey) }
                if let orig = self.originDraftId, !orig.isEmpty { keysToPurge.insert(orig) }
                if let dSess = self.draftSession { keysToPurge.insert(dSess.id) }
                for key in keysToPurge {
                    RoamingDraftSyncManager.shared.markDraftSent(
                        scopeKey: RoamingDraftSyncManager.scopeKey(forLocalKey: key),
                        sendDeleteRequest: true
                    )
                    cacheManager.deleteLocalDraftSession(id: key)
                    cacheManager.clearDraft(key: key)
                    cacheManager.clearDraftImages(key: key)
                    DraftFileStore.shared.clear(key: key)
                    NotificationCenter.default.post(name: .conversationDraftDeleted, object: key)
                }

                if !committedRouteId.isEmpty {
                    Task {
                        await apiClient.recordSmartRouteHistoryOutcome(
                            SmartRouteHistoryOutcomePayload(
                                routeId: committedRouteId,
                                prompt: pending.text,
                                status: "committed",
                                outcome: outcome,
                                chosenAction: candidate.action,
                                chosenProjectId: candidate.projectId,
                                chosenWorkspaceName: candidate.workspaceName,
                                chosenWorkspacePath: candidate.workspacePath,
                                chosenCascadeId: targetCid,
                                chosenTargetTitle: candidate.targetTitle
                            ),
                            baseURL: url
                        )
                    }
                }
                let shouldNavigate = smartRouteState.isViewVisible
                UINotificationFeedbackGenerator().notificationOccurred(.success)
                smartRouteState.phase = .transitioning
                smartRouteState.routeId = ""
                smartRouteState.pendingSubmission = nil
                smartRouteState.candidates = []

                if shouldNavigate && !UIAccessibility.isReduceMotionEnabled {
                    try? await Task.sleep(nanoseconds: 160_000_000)
                }
                smartRouteState.phase = .idle
                if shouldNavigate {
                    NotificationCenter.default.post(name: .openConversationById, object: targetCid)
                }
            } catch {
                guard smartRouteState.epoch == myEpoch else { return }
                self.errorMessage = error.localizedDescription
                cancelSmartRouteToEdit()
            }
            return
        }

        // Branch A: New conversation in workspace or standalone -> materialize in-place via existing sendMessage pipeline!
        let targetProject: ProjectItem
        if candidate.isStandalone {
            targetProject = (candidate.cloud == true) ? ProjectItem.cloudChat(backend: candidate.backend) : ProjectItem.pureChat
        } else {
            let wsUri = candidate.workspaceUri ?? ""
            let wsPid = candidate.projectId
            targetProject = ProjectItem(
                rawId: (wsPid?.isEmpty == false && wsPid != "outside-of-project") ? wsPid : nil,
                name: candidate.workspaceName,
                uri: wsUri,
                path: candidate.workspacePath ?? "",
                isWorkspace: !wsUri.isEmpty,
                isVirtual: wsUri.isEmpty && (wsPid?.isEmpty == false),
                isCloud: candidate.cloud ?? false,
                backend: candidate.backend
            )
        }

        let prevDraftId = self.draftSession?.id ?? self.originDraftId
        self.draftProject = targetProject
        if let sess = self.draftSession {
            self.draftSession = LocalDraftSession(
                id: sess.id,
                project: targetProject,
                draftText: sess.draftText,
                draftImages: sess.draftImages,
                draftSlashCommands: sess.draftSlashCommands,
                createdAt: sess.createdAt,
                updatedAt: Date()
            )
        }
        self.localDraftPermissionMode = pending.permissionMode

        let ok = await self.sendMessage(
            text: pending.text,
            images: pending.images,
            files: pending.files,
            slashCommands: pending.slashes.map(\.name),
            slashOptions: pending.slashes,
            contextItems: pending.contextItems,
            clearsDraft: true,
            overrideClientMessageId: pending.clientMessageId
        )

        guard smartRouteState.epoch == myEpoch else { return }
        if ok {
            if !committedRouteId.isEmpty {
                let newCid = self.cascadeId
                Task {
                    await apiClient.recordSmartRouteHistoryOutcome(
                        SmartRouteHistoryOutcomePayload(
                            routeId: committedRouteId,
                            prompt: pending.text,
                            status: "committed",
                            outcome: outcome,
                            chosenAction: candidate.action,
                            chosenProjectId: candidate.projectId,
                            chosenWorkspaceName: candidate.workspaceName,
                            chosenWorkspacePath: candidate.workspacePath,
                            chosenCascadeId: newCid.isEmpty ? nil : newCid,
                            chosenTargetTitle: candidate.targetTitle
                        ),
                        baseURL: url
                    )
                }
            }
            if let pid = prevDraftId, !pid.isEmpty {
                RoamingDraftSyncManager.shared.markDraftSent(
                    scopeKey: RoamingDraftSyncManager.scopeKey(forLocalKey: pid),
                    sendDeleteRequest: true
                )
                cacheManager.deleteLocalDraftSession(id: pid)
                NotificationCenter.default.post(name: .conversationDraftDeleted, object: pid)
            }
            UINotificationFeedbackGenerator().notificationOccurred(.success)
            smartRouteState.routeId = ""
            smartRouteState.pendingSubmission = nil
            smartRouteState.candidates = []
            smartRouteState.phase = .idle
            self.currentTitle = candidate.isStandalone ? String(localized: "新对话") : candidate.workspaceName
        } else {
            // Restore smart route project marker only while still an unmaterialized draft;
            // if createCascade already succeeded and a subsequent sendMessage failed, keep the materialized project identity.
            if self.isDraftConversation {
                self.draftProject = .smartRoute
                if let sess = self.draftSession {
                    self.draftSession = LocalDraftSession(
                        id: sess.id,
                        project: .smartRoute,
                        draftText: sess.draftText,
                        draftImages: sess.draftImages,
                        draftSlashCommands: sess.draftSlashCommands,
                        createdAt: sess.createdAt,
                        updatedAt: Date()
                    )
                }
            }
            cancelSmartRouteToEdit()
        }
    }
}
