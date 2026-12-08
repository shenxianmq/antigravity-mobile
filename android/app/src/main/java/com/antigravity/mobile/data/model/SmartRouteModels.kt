package com.antigravity.mobile.data.model

import kotlinx.serialization.Serializable
import kotlin.math.roundToInt

@Serializable
data class SmartRouteAttachmentHint(
    val name: String,
    val mimeType: String = ""
)

@Serializable
data class SmartRouteRequest(
    val prompt: String,
    val attachments: List<SmartRouteAttachmentHint>? = null,
    val lang: String? = null
)

@Serializable
data class SmartRouteCandidate(
    val id: String = "",
    val action: String = "create_standalone",
    val projectId: String? = null,
    val workspaceUri: String? = null,
    val workspaceName: String = "",
    val workspacePath: String? = null,
    val targetCascadeId: String? = null,
    val targetTitle: String? = null,
    val lastActiveTime: String? = null,
    val cloud: Boolean = false,
    val backend: String? = null,
    val confidence: Double = 0.5,
    val confidenceLevel: String? = null,
    val reason: String? = null
) {
    val isContinue: Boolean
        get() = action == "continue_conversation" && !targetCascadeId.isNullOrBlank()

    val isStandalone: Boolean
        get() = action == "create_standalone" ||
            (workspaceUri.isNullOrBlank() && (projectId.isNullOrBlank() || projectId == "outside-of-project"))

    val confidencePercent: Int
        get() = (confidence.coerceIn(0.0, 1.0) * 100.0).roundToInt()

    val isHighConfidence: Boolean
        get() = confidenceLevel == "high" || confidencePercent >= 78
}

@Serializable
data class SmartRouteWorkspaceOption(
    val projectId: String? = null,
    val workspaceUri: String? = null,
    val name: String = "",
    val path: String? = null,
    val isStandalone: Boolean = false,
    val cloud: Boolean = false,
    val backend: String? = null,
    val lastActiveTime: String? = null
)

@Serializable
data class SmartRouteResponse(
    val status: String = "ok",
    val routeId: String? = null,
    val mode: String = "disambiguate_10s",
    val countdownSec: Int = 10,
    val candidates: List<SmartRouteCandidate> = emptyList(),
    val workspaces: List<SmartRouteWorkspaceOption> = emptyList(),
    val degraded: Boolean = false,
    val degradedReason: String? = null,
    val engine: String? = null,
    val elapsedMs: Long = 0L
)

@Serializable
data class SmartRouteShortlistItem(
    val cascadeId: String = "",
    val title: String = "",
    val workspaceName: String? = null,
    val age: String? = null,
    val source: String? = null
)

@Serializable
data class SmartRouteDroppedCandidate(
    val action: String? = null,
    val projectId: String? = null,
    val workspaceUri: String? = null,
    val targetCascadeId: String? = null,
    val confidence: Double? = null,
    val reason: String? = null,
    val dropReason: String = ""
)

@Serializable
data class SmartRouteDecisionStep(
    val stage: String = "",
    val status: String? = null,
    val title: String = "",
    val detail: String? = null
)

@Serializable
data class SmartRouteDebugTrace(
    val requestedEngineMode: String? = null,
    val requestedModel: String? = null,
    val servedEngine: String? = null,
    val llmError: String? = null,
    val sentPromptChars: Int? = null,
    val rawReplyChars: Int? = null,
    val indexedWorkspaces: Int? = null,
    val parentContainers: List<String> = emptyList(),
    val mentionedWorkspaces: List<String> = emptyList(),
    val indexedConvPool: Int? = null,
    val shortlistCount: Int? = null,
    val shortlist: List<SmartRouteShortlistItem> = emptyList(),
    val droppedCandidates: List<SmartRouteDroppedCandidate> = emptyList(),
    val deterministicRef: List<SmartRouteCandidate> = emptyList(),
    val calibrationReason: String? = null,
    val steps: List<SmartRouteDecisionStep> = emptyList()
)

@Serializable
data class SmartRouteHistoryEntry(
    val id: String = "",
    val createdAt: String? = null,
    val updatedAt: String? = null,
    val prompt: String = "",
    val attachments: List<String> = emptyList(),
    val mode: String? = null,
    val countdownSec: Int? = null,
    val engine: String? = null,
    val elapsedMs: Long? = null,
    val degraded: Boolean = false,
    val degradedReason: String? = null,
    val workspaceCount: Int? = null,
    val conversationCount: Int? = null,
    val sentPrompt: String? = null,
    val hasSentPrompt: Boolean = false,
    val rawReply: String? = null,
    val debugTrace: SmartRouteDebugTrace? = null,
    val candidates: List<SmartRouteCandidate> = emptyList(),
    val status: String? = null,
    val outcome: String? = null,
    val chosenAction: String? = null,
    val chosenProjectId: String? = null,
    val chosenWorkspaceName: String? = null,
    val chosenWorkspacePath: String? = null,
    val chosenCascadeId: String? = null,
    val chosenTargetTitle: String? = null
)

@Serializable
data class SmartRouteHistoryListResponse(
    val status: String = "ok",
    val items: List<SmartRouteHistoryEntry> = emptyList()
)

@Serializable
data class SmartRouteHistoryDetailResponse(
    val status: String = "ok",
    val item: SmartRouteHistoryEntry? = null
)

enum class SmartRoutePhase {
    IDLE,
    ANALYZING,
    AUTO_COUNTDOWN_3S,
    DISAMBIGUATING_10S,
    PAUSED,
    MANUAL_PICK,
    COMMITTING,
    TRANSITIONING
}

data class SmartRouteUiState(
    val phase: SmartRoutePhase = SmartRoutePhase.IDLE,
    val candidates: List<SmartRouteCandidate> = emptyList(),
    val workspaces: List<SmartRouteWorkspaceOption> = emptyList(),
    val showAllWorkspaces: Boolean = false,
    val workspaceSearchQuery: String = "",
    val countdownTotalMs: Long = 0L,
    val countdownRemainingMs: Long = 0L,
    val navigateToCascadeEvent: Pair<String, String>? = null
) {
    val isActive: Boolean
        get() = phase != SmartRoutePhase.IDLE

    val countdownProgress: Float
        get() = if (countdownTotalMs <= 0L) 0f else (countdownRemainingMs.toFloat() / countdownTotalMs.toFloat()).coerceIn(0f, 1f)

    val countdownDisplaySeconds: Int
        get() = kotlin.math.max(1, kotlin.math.ceil(countdownRemainingMs / 1000.0).toInt())
}
