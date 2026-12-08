import Foundation
import Observation

public struct SmartRouteAttachmentHintPayload: Codable, Sendable, Equatable {
    public let name: String
    public let mimeType: String

    public init(name: String, mimeType: String) {
        self.name = name
        self.mimeType = mimeType
    }
}

public struct SmartRouteRequestPayload: Codable, Sendable {
    public let prompt: String
    public let attachments: [SmartRouteAttachmentHintPayload]?
    public let lang: String?

    public init(prompt: String, attachments: [SmartRouteAttachmentHintPayload]? = nil, lang: String? = nil) {
        self.prompt = prompt
        self.attachments = attachments
        self.lang = lang
    }
}

public struct SmartRouteCandidateItem: Codable, Identifiable, Sendable, Equatable {
    public let id: String
    public let action: String
    public let projectId: String?
    public let workspaceUri: String?
    public let workspaceName: String
    public let workspacePath: String?
    public let targetCascadeId: String?
    public let targetTitle: String?
    public let lastActiveTime: String?
    public let cloud: Bool?
    public let backend: String?
    public let confidence: Double
    public let confidenceLevel: String?
    public let reason: String?

    public var isContinue: Bool {
        action == "continue_conversation" && !(targetCascadeId ?? "").isEmpty
    }

    public var isStandalone: Bool {
        action == "create_standalone" || ((workspaceUri ?? "").isEmpty && (projectId == nil || projectId == "" || projectId == "outside-of-project"))
    }

    public var confidencePercent: Int {
        Int((min(1.0, max(0.0, confidence)) * 100.0).rounded())
    }

    public var isHighConfidence: Bool {
        confidenceLevel == "high" || confidencePercent >= 78
    }
}

public struct SmartRouteWorkspaceOptionItem: Codable, Identifiable, Sendable, Equatable {
    public var id: String {
        if isStandalone == true { return "outside-of-project" }
        if let projectId, !projectId.isEmpty { return "pid:\(projectId)" }
        if let workspaceUri, !workspaceUri.isEmpty { return "uri:\(workspaceUri)" }
        return "name:\(name)"
    }
    public let projectId: String?
    public let workspaceUri: String?
    public let name: String
    public let path: String?
    public let isStandalone: Bool?
    public let cloud: Bool?
    public let backend: String?
    public let lastActiveTime: String?
}

public struct SmartRouteResponsePayload: Codable, Sendable {
    public let status: String?
    public let routeId: String?
    public let mode: String?
    public let countdownSec: Int?
    public let candidates: [SmartRouteCandidateItem]?
    public let workspaces: [SmartRouteWorkspaceOptionItem]?
    public let degraded: Bool?
    public let degradedReason: String?
    public let engine: String?
    public let elapsedMs: Int64?
}

public struct SmartRouteShortlistItem: Codable, Identifiable, Sendable, Equatable {
    public var id: String { cascadeId }
    public let cascadeId: String
    public let title: String
    public let workspaceName: String?
    public let age: String?
    public let source: String?
}

public struct SmartRouteDroppedCandidateItem: Codable, Sendable, Equatable {
    public let action: String?
    public let projectId: String?
    public let workspaceUri: String?
    public let targetCascadeId: String?
    public let confidence: Double?
    public let reason: String?
    public let dropReason: String
}

public struct SmartRouteDecisionStepItem: Codable, Sendable, Equatable {
    public let stage: String
    public let status: String?
    public let title: String
    public let detail: String?
}

public struct SmartRouteDebugTracePayload: Codable, Sendable, Equatable {
    public let requestedEngineMode: String?
    public let requestedModel: String?
    public let servedEngine: String?
    public let llmError: String?
    public let sentPromptChars: Int?
    public let rawReplyChars: Int?
    public let indexedWorkspaces: Int?
    public let parentContainers: [String]?
    public let mentionedWorkspaces: [String]?
    public let indexedConvPool: Int?
    public let shortlistCount: Int?
    public let shortlist: [SmartRouteShortlistItem]?
    public let droppedCandidates: [SmartRouteDroppedCandidateItem]?
    public let deterministicRef: [SmartRouteCandidateItem]?
    public let calibrationReason: String?
    public let steps: [SmartRouteDecisionStepItem]?
}

public struct SmartRouteHistoryEntryItem: Codable, Identifiable, Sendable, Equatable {
    public let id: String
    public let createdAt: String?
    public let updatedAt: String?
    public let prompt: String
    public let attachments: [String]?
    public let mode: String?
    public let countdownSec: Int?
    public let engine: String?
    public let elapsedMs: Int64?
    public let degraded: Bool?
    public let degradedReason: String?
    public let workspaceCount: Int?
    public let conversationCount: Int?
    public let sentPrompt: String?
    public let hasSentPrompt: Bool?
    public let rawReply: String?
    public let debugTrace: SmartRouteDebugTracePayload?
    public let candidates: [SmartRouteCandidateItem]?
    public let status: String?
    public let outcome: String?
    public let chosenAction: String?
    public let chosenProjectId: String?
    public let chosenWorkspaceName: String?
    public let chosenWorkspacePath: String?
    public let chosenCascadeId: String?
    public let chosenTargetTitle: String?
}

public struct SmartRouteHistoryListResponse: Codable, Sendable {
    public let status: String?
    public let items: [SmartRouteHistoryEntryItem]?
}

public struct SmartRouteHistoryDetailResponse: Codable, Sendable {
    public let status: String?
    public let item: SmartRouteHistoryEntryItem?
}

public struct SmartRouteHistoryOutcomePayload: Encodable, Sendable {
    public let routeId: String
    public let prompt: String?
    public let status: String
    public let outcome: String
    public let chosenAction: String?
    public let chosenProjectId: String?
    public let chosenWorkspaceName: String?
    public let chosenWorkspacePath: String?
    public let chosenCascadeId: String?
    public let chosenTargetTitle: String?

    public init(
        routeId: String,
        prompt: String? = nil,
        status: String,
        outcome: String,
        chosenAction: String? = nil,
        chosenProjectId: String? = nil,
        chosenWorkspaceName: String? = nil,
        chosenWorkspacePath: String? = nil,
        chosenCascadeId: String? = nil,
        chosenTargetTitle: String? = nil
    ) {
        self.routeId = routeId
        self.prompt = prompt
        self.status = status
        self.outcome = outcome
        self.chosenAction = chosenAction
        self.chosenProjectId = chosenProjectId
        self.chosenWorkspaceName = chosenWorkspaceName
        self.chosenWorkspacePath = chosenWorkspacePath
        self.chosenCascadeId = chosenCascadeId
        self.chosenTargetTitle = chosenTargetTitle
    }
}

public enum SmartRouteTriagePhase: String, Sendable, Equatable {
    case idle
    case analyzing
    case autoCountdown3s
    case disambiguating10s
    case paused
    case manualPick
    case committing
    case transitioning
}

public struct SmartRoutePendingSubmission: Sendable {
    public let text: String
    public let images: [Data]
    public let files: [DraftFile]
    public let slashes: [SlashCommandOption]
    public let contextItems: [ContextMentionItem]
    public let permissionMode: String?
    public let model: String
    public let clientMessageId: String
}

@Observable
@MainActor
public final class SmartRouteTriageState {
    public var phase: SmartRouteTriagePhase = .idle
    public var epoch: UInt64 = 0
    public var routeId: String = ""
    public var isViewVisible: Bool = true
    public var visibilityPaused: Bool = false
    public var candidates: [SmartRouteCandidateItem] = []
    public var workspaces: [SmartRouteWorkspaceOptionItem] = []
    public var showAllWorkspaces: Bool = false
    public var workspaceSearchQuery: String = ""
    public var countdownTotalSeconds: Double = 0
    public var countdownRemainingSeconds: Double = 0
    public var pendingSubmission: SmartRoutePendingSubmission? = nil

    @ObservationIgnored public var routeTask: Task<Void, Never>? = nil
    @ObservationIgnored public var countdownTask: Task<Void, Never>? = nil

    public init() {}

    public var isActive: Bool {
        phase != .idle
    }

    public var countdownProgress: Double {
        guard countdownTotalSeconds > 0 else { return 0 }
        return min(1.0, max(0.0, countdownRemainingSeconds / countdownTotalSeconds))
    }

    public var countdownDisplaySeconds: Int {
        max(1, Int(ceil(countdownRemainingSeconds)))
    }
}
