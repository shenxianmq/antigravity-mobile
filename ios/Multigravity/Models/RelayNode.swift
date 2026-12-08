import Foundation

/// A managed relay or public entry node for a paired gateway (built-in reserved official relay,
/// self-hosted mgy-relay reverse tunnel, or direct public entry URL).
public struct RelayNodeItem: Codable, Identifiable, Equatable, Sendable {
    public static let officialID = "official"
    public static let kindOfficial = "official"
    public static let kindByoRelay = "byo_relay"
    public static let kindDirectURL = "direct_url"

    public var id: String
    public var name: String
    public var kind: String
    public var builtin: Bool
    public var fromEnv: Bool
    public var enabled: Bool
    public var publicUrl: String
    public var endpoint: String?
    public var hasToken: Bool
    public var activeNodeId: String?
    public var status: String?
    public var lastError: String?
    public var isLocalOnly: Bool

    public init(
        id: String,
        name: String,
        kind: String,
        builtin: Bool = false,
        fromEnv: Bool = false,
        enabled: Bool = true,
        publicUrl: String = "",
        endpoint: String? = nil,
        hasToken: Bool = false,
        activeNodeId: String? = nil,
        status: String? = nil,
        lastError: String? = nil,
        isLocalOnly: Bool = false
    ) {
        self.id = id
        self.name = name
        self.kind = kind
        self.builtin = builtin
        self.fromEnv = fromEnv
        self.enabled = enabled
        self.publicUrl = publicUrl
        self.endpoint = endpoint
        self.hasToken = hasToken
        self.activeNodeId = activeNodeId
        self.status = status
        self.lastError = lastError
        self.isLocalOnly = isLocalOnly
    }

    private enum CodingKeys: String, CodingKey {
        case id, name, kind, builtin, fromEnv, enabled, publicUrl, endpoint, hasToken, activeNodeId, status, lastError, isLocalOnly
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        let decodedID = try c.decode(String.self, forKey: .id)
        self.id = decodedID
        self.name = (try c.decodeIfPresent(String.self, forKey: .name)) ?? ""
        self.kind = (try c.decodeIfPresent(String.self, forKey: .kind)) ?? (decodedID == Self.officialID ? Self.kindOfficial : Self.kindDirectURL)
        self.builtin = (try c.decodeIfPresent(Bool.self, forKey: .builtin)) ?? (decodedID == Self.officialID)
        self.fromEnv = (try c.decodeIfPresent(Bool.self, forKey: .fromEnv)) ?? false
        self.enabled = (try c.decodeIfPresent(Bool.self, forKey: .enabled)) ?? true
        self.publicUrl = (try c.decodeIfPresent(String.self, forKey: .publicUrl)) ?? ""
        self.endpoint = try c.decodeIfPresent(String.self, forKey: .endpoint)
        self.hasToken = (try c.decodeIfPresent(Bool.self, forKey: .hasToken)) ?? false
        self.activeNodeId = try c.decodeIfPresent(String.self, forKey: .activeNodeId)
        self.status = try c.decodeIfPresent(String.self, forKey: .status)
        self.lastError = try c.decodeIfPresent(String.self, forKey: .lastError)
        self.isLocalOnly = (try c.decodeIfPresent(Bool.self, forKey: .isLocalOnly)) ?? false
    }

    public var isOfficial: Bool {
        id == Self.officialID || kind == Self.kindOfficial || builtin
    }

    public var isByoRelay: Bool {
        kind == Self.kindByoRelay
    }

    public var isDirectURL: Bool {
        kind == Self.kindDirectURL
    }

    public var normalizedURLString: String? {
        let trimmed = publicUrl.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty, let url = AppSettings.normalize(raw: trimmed) else {
            return nil
        }
        return url.absoluteString.trimmingCharacters(in: CharacterSet(charactersIn: "/"))
    }

    public var hostDisplay: String {
        guard let norm = normalizedURLString, let url = URL(string: norm), let host = url.host else {
            return publicUrl
        }
        if let port = url.port {
            return "\(host):\(port)"
        }
        return host
    }

    public var displayTitle: String {
        if isOfficial {
            return String(localized: "官方中继")
        }
        let trimmed = name.trimmingCharacters(in: .whitespacesAndNewlines)
        return trimmed.isEmpty ? hostDisplay : trimmed
    }

    public static func defaultOfficialPlaceholder(publicUrl: String = "", enabled: Bool = true) -> RelayNodeItem {
        RelayNodeItem(
            id: officialID,
            name: "官方中继",
            kind: kindOfficial,
            builtin: true,
            fromEnv: false,
            enabled: enabled,
            publicUrl: publicUrl,
            endpoint: nil,
            hasToken: false,
            activeNodeId: nil,
            status: enabled ? (publicUrl.isEmpty ? "connecting" : "connected") : "disabled",
            lastError: nil,
            isLocalOnly: false
        )
    }
}

public struct RelaysSnapshotResponse: Codable, Sendable {
    public let rev: Int64
    public let nodes: [RelayNodeItem]
    public let node: RelayNodeItem?
}

public struct RelayNodeUpsertPayload: Encodable, Sendable {
    public let id: String?
    public let name: String?
    public let kind: String?
    public let publicUrl: String?
    public let endpoint: String?
    public let token: String?
    public let enabled: Bool?

    public init(
        id: String? = nil,
        name: String? = nil,
        kind: String? = nil,
        publicUrl: String? = nil,
        endpoint: String? = nil,
        token: String? = nil,
        enabled: Bool? = nil
    ) {
        self.id = id
        self.name = name
        self.kind = kind
        self.publicUrl = publicUrl
        self.endpoint = endpoint
        self.token = token
        self.enabled = enabled
    }
}
