package com.antigravity.mobile.ui.viewmodel

import androidx.lifecycle.viewModelScope
import com.antigravity.mobile.data.model.AttachmentFile
import com.antigravity.mobile.data.model.ContextMentionItem
import com.antigravity.mobile.data.model.ProjectItem
import com.antigravity.mobile.data.model.SlashCommandOption
import com.antigravity.mobile.data.model.SmartRouteAttachmentHint
import com.antigravity.mobile.data.model.SmartRouteCandidate
import com.antigravity.mobile.data.model.SmartRoutePhase
import com.antigravity.mobile.data.model.SmartRouteUiState
import com.antigravity.mobile.data.model.SmartRouteWorkspaceOption
import com.antigravity.mobile.data.service.AttachmentRules
import com.antigravity.mobile.data.service.updateCascadePermissionPreset
import com.antigravity.mobile.ui.util.loc
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.put
import java.util.Locale
import java.util.UUID

internal data class SmartRoutePendingSubmission(
    val text: String,
    val images: List<AttachmentImage>,
    val files: List<AttachmentFile>,
    val slashes: List<SlashCommandOption>,
    val contextItems: List<ContextMentionItem>,
    val permissionMode: String?,
    val model: String,
    val draftScopeKey: String?,
    val clientMessageId: String
)

fun ChatViewModel.isSmartRouteDraftSession(): Boolean {
    val cid = _uiState.value.cascadeId
    if (!cid.startsWith("local_draft_")) return false
    if (cid.startsWith("local_draft_smart_")) return true
    if (currentDraftProject?.isSmartRoute == true) return true
    return prefs?.getLocalDraftSession(cid)?.project?.isSmartRoute == true
}

fun ChatViewModel.beginSmartRouteTriage() {
    val text = _inputText.value.trim()
    val images = _uiState.value.selectedImages
    val files = _uiState.value.selectedFiles
    val slashes = _uiState.value.selectedSlashCommands
    val ctxItems = _uiState.value.selectedContextItems
    if (text.isEmpty() && images.isEmpty() && files.isEmpty() && slashes.isEmpty() && ctxItems.isEmpty()) return

    val cid = _uiState.value.cascadeId
    val scopeKey = draftSyncManager?.scopeKeyFor(cid)
    val capturedPerm = _uiState.value.localDraftPermissionMode
    val submission = SmartRoutePendingSubmission(
        text = text,
        images = images,
        files = files,
        slashes = slashes,
        contextItems = ctxItems,
        permissionMode = capturedPerm,
        model = _uiState.value.activeModel,
        draftScopeKey = scopeKey,
        clientMessageId = UUID.randomUUID().toString()
    )

    smartRouteJob?.cancel()
    smartRouteTimerJob?.cancel()
    smartRouteEpoch += 1L
    val myEpoch = smartRouteEpoch
    smartRouteId = ""
    smartRouteVisibilityPaused = false
    smartRoutePending = submission

    _inputText.value = ""
    _uiState.value = _uiState.value.copy(
        selectedImages = emptyList(),
        selectedFiles = emptyList(),
        selectedSlashCommands = emptyList(),
        selectedContextItems = emptyList(),
        errorMessage = null,
        smartRoute = SmartRouteUiState(phase = SmartRoutePhase.ANALYZING)
    )

    val hints = buildList {
        images.forEachIndexed { index, img ->
            add(SmartRouteAttachmentHint(name = "image_${index + 1}.jpg", mimeType = img.mimeType.ifBlank { "image/jpeg" }))
        }
        files.forEach { f ->
            add(SmartRouteAttachmentHint(name = f.name, mimeType = f.mimeType.ifBlank { "application/octet-stream" }))
        }
    }

    smartRouteJob = viewModelScope.launch {
        val routeRes = apiClient.smartRoute(
            prompt = text,
            attachments = hints,
            lang = Locale.getDefault().toLanguageTag()
        )
        if (!isActive || smartRouteEpoch != myEpoch) return@launch

        routeRes.onSuccess { resp ->
            if (smartRouteEpoch != myEpoch) return@onSuccess
            smartRouteId = resp.routeId.orEmpty()
            val wsList = resp.workspaces.ifEmpty { loadFallbackSmartRouteWorkspaces() }
            if (resp.candidates.isEmpty()) {
                _uiState.value = _uiState.value.copy(
                    smartRoute = _uiState.value.smartRoute.copy(
                        phase = SmartRoutePhase.MANUAL_PICK,
                        workspaces = wsList
                    )
                )
                return@onSuccess
            }
            val isAuto3s = resp.mode == "auto_3s"
            val rawSec = resp.countdownSec
            if (!smartRouteViewVisible) {
                smartRouteTimerJob?.cancel()
                smartRouteTimerJob = null
                smartRouteVisibilityPaused = false
                _uiState.value = _uiState.value.copy(
                    smartRoute = SmartRouteUiState(
                        phase = SmartRoutePhase.PAUSED,
                        candidates = resp.candidates,
                        workspaces = wsList
                    )
                )
                return@onSuccess
            }
            if (isAuto3s && rawSec < 0) {
                _uiState.value = _uiState.value.copy(
                    smartRoute = SmartRouteUiState(
                        phase = SmartRoutePhase.AUTO_COUNTDOWN_3S,
                        candidates = resp.candidates,
                        workspaces = wsList
                    )
                )
                resp.candidates.firstOrNull()?.let { commitSmartRouteCandidate(it, outcome = "auto") }
                return@onSuccess
            }
            if (rawSec <= 0) {
                smartRouteTimerJob?.cancel()
                smartRouteTimerJob = null
                _uiState.value = _uiState.value.copy(
                    smartRoute = SmartRouteUiState(
                        phase = SmartRoutePhase.PAUSED,
                        candidates = resp.candidates,
                        workspaces = wsList
                    )
                )
                return@onSuccess
            }
            val totalMs = rawSec * 1000L
            _uiState.value = _uiState.value.copy(
                smartRoute = SmartRouteUiState(
                    phase = if (isAuto3s) SmartRoutePhase.AUTO_COUNTDOWN_3S else SmartRoutePhase.DISAMBIGUATING_10S,
                    candidates = resp.candidates,
                    workspaces = wsList,
                    countdownTotalMs = totalMs,
                    countdownRemainingMs = totalMs
                )
            )
            startSmartRouteCountdownTimer(totalMs = totalMs, expectedEpoch = myEpoch)
        }.onFailure { err ->
            if (err is CancellationException || smartRouteEpoch != myEpoch) return@onFailure
            val wsList = loadFallbackSmartRouteWorkspaces()
            _uiState.value = _uiState.value.copy(
                smartRoute = _uiState.value.smartRoute.copy(
                    phase = SmartRoutePhase.MANUAL_PICK,
                    workspaces = wsList
                )
            )
        }
    }
}

private suspend fun ChatViewModel.loadFallbackSmartRouteWorkspaces(): List<SmartRouteWorkspaceOption> {
    val base = mutableListOf(
        SmartRouteWorkspaceOption(
            projectId = "outside-of-project",
            workspaceUri = "",
            name = "新建独立会话".loc,
            isStandalone = true
        )
    )
    val fetched = apiClient.fetchProjects().getOrNull().orEmpty()
    for (p in fetched) {
        if (p.isPureChat || p.isSmartRoute) continue
        base.add(
            SmartRouteWorkspaceOption(
                projectId = p.rawId,
                workspaceUri = p.uri,
                name = p.displayName,
                path = p.path,
                isStandalone = false,
                cloud = p.isCloud,
                backend = p.backend,
                lastActiveTime = p.lastActive
            )
        )
    }
    return base
}

fun ChatViewModel.setSmartRouteViewVisible(visible: Boolean) {
    smartRouteViewVisible = visible
    val sr = _uiState.value.smartRoute
    if (!visible) {
        if (sr.phase == SmartRoutePhase.AUTO_COUNTDOWN_3S || sr.phase == SmartRoutePhase.DISAMBIGUATING_10S) {
            smartRouteTimerJob?.cancel()
            smartRouteTimerJob = null
            smartRouteVisibilityPaused = true
        }
        return
    }
    if (smartRouteVisibilityPaused && (sr.phase == SmartRoutePhase.AUTO_COUNTDOWN_3S || sr.phase == SmartRoutePhase.DISAMBIGUATING_10S)) {
        smartRouteVisibilityPaused = false
        val graceMs = if (sr.phase == SmartRoutePhase.AUTO_COUNTDOWN_3S) 1600L else 2500L
        val total = kotlin.math.max(graceMs, sr.countdownTotalMs)
        val resumeMs = sr.countdownRemainingMs.coerceIn(graceMs, total)
        startSmartRouteCountdownTimer(totalMs = total, expectedEpoch = smartRouteEpoch, overrideRemainMs = resumeMs)
    }
}

private fun ChatViewModel.startSmartRouteCountdownTimer(totalMs: Long, expectedEpoch: Long, overrideRemainMs: Long? = null) {
    smartRouteTimerJob?.cancel()
    val initRemain = (overrideRemainMs ?: totalMs).coerceIn(500L, totalMs)
    if (!smartRouteViewVisible) {
        smartRouteVisibilityPaused = true
        return
    }
    smartRouteVisibilityPaused = false
    val deadline = System.currentTimeMillis() + initRemain
    smartRouteTimerJob = viewModelScope.launch {
        while (isActive) {
            delay(80L)
            if (!isActive || smartRouteEpoch != expectedEpoch) return@launch
            val curPhase = _uiState.value.smartRoute.phase
            if (curPhase != SmartRoutePhase.AUTO_COUNTDOWN_3S && curPhase != SmartRoutePhase.DISAMBIGUATING_10S) {
                return@launch
            }
            if (!smartRouteViewVisible) {
                smartRouteVisibilityPaused = true
                return@launch
            }
            val rem = (deadline - System.currentTimeMillis()).coerceAtLeast(0L)
            _uiState.value = _uiState.value.copy(
                smartRoute = _uiState.value.smartRoute.copy(countdownRemainingMs = rem)
            )
            if (rem <= 0L) {
                val top = _uiState.value.smartRoute.candidates.firstOrNull()
                if (top != null) {
                    commitSmartRouteCandidate(top, outcome = "auto")
                }
                return@launch
            }
        }
    }
}

fun ChatViewModel.pauseSmartRouteCountdown(expandWorkspaces: Boolean = false) {
    smartRouteTimerJob?.cancel()
    smartRouteTimerJob = null
    val sr = _uiState.value.smartRoute
    val nextPhase = if (sr.phase == SmartRoutePhase.AUTO_COUNTDOWN_3S || sr.phase == SmartRoutePhase.DISAMBIGUATING_10S) {
        SmartRoutePhase.PAUSED
    } else {
        sr.phase
    }
    val nextShowWs = if (expandWorkspaces) !sr.showAllWorkspaces || sr.phase == SmartRoutePhase.AUTO_COUNTDOWN_3S else sr.showAllWorkspaces
    _uiState.value = _uiState.value.copy(
        smartRoute = sr.copy(
            phase = nextPhase,
            showAllWorkspaces = nextShowWs
        )
    )
    if (nextShowWs && sr.workspaces.isEmpty()) {
        viewModelScope.launch {
            val ws = loadFallbackSmartRouteWorkspaces()
            _uiState.value = _uiState.value.copy(
                smartRoute = _uiState.value.smartRoute.copy(workspaces = ws)
            )
        }
    }
}

fun ChatViewModel.updateSmartRouteWorkspaceSearch(query: String) {
    smartRouteTimerJob?.cancel()
    smartRouteTimerJob = null
    val sr = _uiState.value.smartRoute
    val nextPhase = if (sr.phase == SmartRoutePhase.DISAMBIGUATING_10S || sr.phase == SmartRoutePhase.AUTO_COUNTDOWN_3S) {
        SmartRoutePhase.PAUSED
    } else {
        sr.phase
    }
    _uiState.value = _uiState.value.copy(
        smartRoute = sr.copy(
            phase = nextPhase,
            workspaceSearchQuery = query
        )
    )
}

fun ChatViewModel.switchSmartRouteToManualPick() {
    smartRouteEpoch += 1L
    smartRouteJob?.cancel()
    smartRouteJob = null
    smartRouteTimerJob?.cancel()
    smartRouteTimerJob = null
    val existingWs = _uiState.value.smartRoute.workspaces
    _uiState.value = _uiState.value.copy(
        smartRoute = _uiState.value.smartRoute.copy(
            phase = SmartRoutePhase.MANUAL_PICK,
            showAllWorkspaces = true
        )
    )
    if (existingWs.isEmpty()) {
        viewModelScope.launch {
            val ws = loadFallbackSmartRouteWorkspaces()
            _uiState.value = _uiState.value.copy(
                smartRoute = _uiState.value.smartRoute.copy(workspaces = ws)
            )
        }
    }
}

fun ChatViewModel.cancelSmartRouteToEdit() {
    val curRouteId = smartRouteId
    val curPhase = _uiState.value.smartRoute.phase
    if (curRouteId.isNotBlank() && curPhase != SmartRoutePhase.IDLE && curPhase != SmartRoutePhase.COMMITTING && curPhase != SmartRoutePhase.TRANSITIONING) {
        viewModelScope.launch {
            apiClient.recordSmartRouteHistoryOutcome(buildJsonObject {
                put("routeId", curRouteId)
                put("status", "cancelled")
                put("outcome", "cancelled")
            })
        }
    }
    smartRouteEpoch += 1L
    smartRouteId = ""
    smartRouteVisibilityPaused = false
    smartRouteJob?.cancel()
    smartRouteJob = null
    smartRouteTimerJob?.cancel()
    smartRouteTimerJob = null

    val pending = smartRoutePending
    smartRoutePending = null

    if (pending != null) {
        _inputText.value = pending.text
        _uiState.value = _uiState.value.copy(
            selectedImages = pending.images,
            selectedFiles = pending.files,
            selectedSlashCommands = pending.slashes,
            selectedContextItems = pending.contextItems,
            localDraftPermissionMode = pending.permissionMode,
            smartRoute = SmartRouteUiState(phase = SmartRoutePhase.IDLE)
        )
    } else {
        _uiState.value = _uiState.value.copy(
            smartRoute = SmartRouteUiState(phase = SmartRoutePhase.IDLE)
        )
    }
}

fun ChatViewModel.consumeSmartRouteNavigationEvent() {
    if (_uiState.value.smartRoute.navigateToCascadeEvent != null) {
        _uiState.value = _uiState.value.copy(
            smartRoute = SmartRouteUiState(phase = SmartRoutePhase.IDLE)
        )
    }
}

fun ChatViewModel.commitSmartRouteWorkspaceOption(option: SmartRouteWorkspaceOption) {
    val isStandalone = option.isStandalone ||
        (option.workspaceUri.isNullOrBlank() && (option.projectId.isNullOrBlank() || option.projectId == "outside-of-project"))
    commitSmartRouteCandidate(
        SmartRouteCandidate(
            id = option.projectId ?: option.name,
            action = if (isStandalone) "create_standalone" else "create_in_workspace",
            projectId = if (isStandalone) "outside-of-project" else option.projectId,
            workspaceUri = if (isStandalone) "" else option.workspaceUri,
            workspaceName = option.name,
            workspacePath = option.path,
            cloud = option.cloud,
            backend = option.backend,
            confidence = 1.0,
            confidenceLevel = "high"
        ),
        outcome = "manual_workspace"
    )
}

fun ChatViewModel.commitSmartRouteContinueAsNewInWorkspace(candidate: SmartRouteCandidate) {
    val isStandalone = candidate.workspaceUri.isNullOrBlank() &&
        (candidate.projectId.isNullOrBlank() || candidate.projectId == "outside-of-project")
    commitSmartRouteCandidate(
        candidate.copy(
            id = "${candidate.id}_new",
            action = if (isStandalone) "create_standalone" else "create_in_workspace",
            projectId = if (isStandalone) "outside-of-project" else candidate.projectId,
            workspaceUri = if (isStandalone) "" else candidate.workspaceUri,
            targetCascadeId = null,
            targetTitle = null,
            reason = "改为在该工作区新建对话".loc
        )
    )
}

fun ChatViewModel.commitSmartRouteCandidate(candidate: SmartRouteCandidate, outcome: String = "manual") {
    val sr = _uiState.value.smartRoute
    // Atomic state lock: prevents race between 0ms countdown expiry and manual "Open Now" tap.
    if (sr.phase == SmartRoutePhase.COMMITTING || sr.phase == SmartRoutePhase.TRANSITIONING) return
    val pending = smartRoutePending ?: return
    val committedRouteId = smartRouteId

    smartRouteJob?.cancel()
    smartRouteJob = null
    smartRouteTimerJob?.cancel()
    smartRouteTimerJob = null
    smartRouteVisibilityPaused = false
    val myEpoch = smartRouteEpoch

    _uiState.value = _uiState.value.copy(
        smartRoute = sr.copy(phase = SmartRoutePhase.COMMITTING)
    )

    if (candidate.isContinue && !candidate.targetCascadeId.isNullOrBlank()) {
        val targetCid = candidate.targetCascadeId
        val oldDraftId = _uiState.value.cascadeId
        viewModelScope.launch {
            if (!pending.permissionMode.isNullOrBlank()) {
                val permRes = apiClient.updateCascadePermissionPreset(targetCid, pending.permissionMode)
                if (permRes.isFailure) {
                    if (smartRouteEpoch == myEpoch) {
                        val errMsg = permRes.exceptionOrNull()?.message.orEmpty()
                        cancelSmartRouteToEdit()
                        _uiState.value = _uiState.value.copy(errorMessage = "单对话审核模式切换失败: %s".loc(errMsg))
                    }
                    return@launch
                }
            }

            val resolvedImages = resolveImagePayloadsForSend(pending.images)
            val bodyText = AttachmentRules.appendBlock(pending.text, pending.files)
            val attachmentIds = pending.files.mapNotNull { it.attachmentId }
            val cleanSlashes = pending.slashes.map { it.name.trim() }.filter { it.isNotEmpty() }

            val sendRes = apiClient.sendMessage(
                cascadeId = targetCid,
                text = bodyText,
                model = pending.model,
                images = resolvedImages.inlineImages,
                clientMessageId = pending.clientMessageId,
                attachmentIds = attachmentIds,
                mediaAttachmentIds = resolvedImages.mediaAttachmentIds,
                slashCommands = cleanSlashes,
                contextItems = pending.contextItems,
                draftScopeKey = pending.draftScopeKey,
                useCloudDraft = false
            )

            if (smartRouteEpoch != myEpoch) return@launch
            sendRes.onSuccess {
                if (oldDraftId.startsWith("local_draft_")) {
                    prefs?.let { p ->
                        p.deleteLocalDraftSession(oldDraftId)
                        p.clearDraftText(oldDraftId)
                        p.clearDraftImages(oldDraftId)
                        p.clearDraftFiles(oldDraftId)
                    }
                    draftSyncManager?.onLocalDraftSent(
                        scopeKey = pending.draftScopeKey,
                        newCascadeId = targetCid,
                        sendRemoteTombstone = true
                    )
                }
                if (committedRouteId.isNotBlank()) {
                    apiClient.recordSmartRouteHistoryOutcome(buildJsonObject {
                        put("routeId", committedRouteId)
                        put("prompt", pending.text)
                        put("status", "committed")
                        put("outcome", outcome)
                        put("chosenAction", candidate.action)
                        candidate.projectId?.let { put("chosenProjectId", it) }
                        put("chosenWorkspaceName", candidate.workspaceName)
                        candidate.workspacePath?.let { put("chosenWorkspacePath", it) }
                        put("chosenCascadeId", targetCid)
                        candidate.targetTitle?.let { put("chosenTargetTitle", it) }
                    })
                }
                smartRoutePending = null
                smartRouteId = ""
                val navTitle = candidate.targetTitle?.takeIf { it.isNotBlank() } ?: candidate.workspaceName
                val shouldNav = smartRouteViewVisible
                _uiState.value = _uiState.value.copy(
                    localDraftPermissionMode = null,
                    smartRoute = if (shouldNav) {
                        SmartRouteUiState(
                            phase = SmartRoutePhase.TRANSITIONING,
                            navigateToCascadeEvent = Pair(targetCid, navTitle)
                        )
                    } else {
                        SmartRouteUiState(phase = SmartRoutePhase.IDLE)
                    }
                )
            }.onFailure { err ->
                if (smartRouteEpoch == myEpoch) {
                    cancelSmartRouteToEdit()
                    _uiState.value = _uiState.value.copy(errorMessage = "发送失败: %s".loc(err.message.orEmpty()))
                }
            }
        }
        return
    }

    // Branch A: New conversation in workspace or standalone -> materialize in-place via battle-tested sendMessage pipeline!
    val targetProject = if (candidate.isStandalone) {
        if (candidate.cloud) ProjectItem.cloudChat(candidate.backend) else ProjectItem.PURE_CHAT
    } else {
        val wsUri = candidate.workspaceUri.orEmpty()
        val wsPid = candidate.projectId?.takeIf { it.isNotBlank() && it != "outside-of-project" }
        ProjectItem(
            rawId = wsPid,
            name = candidate.workspaceName.ifBlank { "Workspace" },
            uri = wsUri,
            path = candidate.workspacePath.orEmpty(),
            isWorkspace = wsUri.isNotEmpty(),
            isVirtual = wsUri.isEmpty() && wsPid != null,
            isCloud = candidate.cloud,
            backend = candidate.backend
        )
    }

    val cid = _uiState.value.cascadeId
    currentDraftProject = targetProject
    if (cid.startsWith("local_draft_")) {
        prefs?.getLocalDraftSession(cid)?.let { existing ->
            prefs.saveLocalDraftSession(existing.copy(project = targetProject))
        }
    }

    val submittedAttIds = buildSet<String> {
        pending.images.mapNotNull { it.attachmentId?.trim()?.lowercase()?.takeIf { id -> id.isNotEmpty() } }.forEach { add(it) }
        pending.files.mapNotNull { it.attachmentId?.trim()?.lowercase()?.takeIf { id -> id.isNotEmpty() } }.forEach { add(it) }
    }
    draftSyncManager?.onLocalDraftSent(
        pending.draftScopeKey,
        submittedText = pending.text,
        submittedAttachmentIds = submittedAttIds
    )

    if (committedRouteId.isNotBlank()) {
        viewModelScope.launch {
            apiClient.recordSmartRouteHistoryOutcome(buildJsonObject {
                put("routeId", committedRouteId)
                put("prompt", pending.text)
                put("status", "committed")
                put("outcome", outcome)
                put("chosenAction", candidate.action)
                candidate.projectId?.let { put("chosenProjectId", it) }
                put("chosenWorkspaceName", candidate.workspaceName)
                candidate.workspacePath?.let { put("chosenWorkspacePath", it) }
            })
        }
    }

    smartRoutePending = null
    smartRouteId = ""
    _uiState.value = _uiState.value.copy(
        localDraftPermissionMode = pending.permissionMode,
        smartRoute = SmartRouteUiState(phase = SmartRoutePhase.IDLE)
    )

    sendMessage(
        text = pending.text,
        attachments = pending.images,
        files = pending.files,
        slashCommands = pending.slashes.map { it.name },
        slashOptions = pending.slashes,
        consumeDraftContextItems = false,
        draftScopeKey = pending.draftScopeKey,
        overrideClientMessageId = pending.clientMessageId,
        overrideContextItems = pending.contextItems
    )
}
