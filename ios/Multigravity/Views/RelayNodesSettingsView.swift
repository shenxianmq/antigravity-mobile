import SwiftUI
import UIKit

/// Multi-relay node manager (personal edition):
/// - Automatic lowest-latency selection across all enabled relay nodes (with LAN direct fast-path)
/// - Built-in reserved Official Relay node (never deletable, hot enable/disable)
/// - Unified custom relay & direct-entry nodes (including auto-migrated legacy custom URLs)
/// - Instant enable/disable toggle per node + optional manual pin to lock any enabled node
struct RelayNodesSettingsView: View {
    var linkMonitor: ConversationEventsClient? = nil

    private enum EditorTarget: Identifiable {
        case add
        case edit(RelayNodeItem)

        var id: String {
            switch self {
            case .add: return "add"
            case .edit(let node): return "edit:\(node.id)"
            }
        }

        var existingNode: RelayNodeItem? {
            switch self {
            case .add: return nil
            case .edit(let node): return node
            }
        }
    }

    @State private var settings = AppSettings.shared
    @State private var connectionManager = ConnectionManager.shared
    @State private var isLoading = false
    @State private var isProbingAll = false
    @State private var mutatingNodeIDs: Set<String> = []
    @State private var errorMessage: String? = nil
    @State private var editorTarget: EditorTarget? = nil
    @State private var pendingDisableNode: RelayNodeItem? = nil
    @State private var followUpPollTask: Task<Void, Never>? = nil

    private var displayedNodes: [RelayNodeItem] {
        if !settings.relayNodes.isEmpty {
            return settings.relayNodes
        }
        let fallbackCloud = settings.primaryCloudURL ?? settings.relayServerURL ?? ""
        let isOfficialCloud = !fallbackCloud.isEmpty && RelayPoolResolver.shared.isOfficialOrPoolHost(fallbackCloud)
        var list = [RelayNodeItem.defaultOfficialPlaceholder(publicUrl: isOfficialCloud ? fallbackCloud : "", enabled: isOfficialCloud)]
        if !fallbackCloud.isEmpty && !isOfficialCloud {
            list.append(RelayNodeItem(
                id: "env-custom",
                name: String(localized: "自建中继"),
                kind: RelayNodeItem.kindByoRelay,
                builtin: false,
                fromEnv: true,
                enabled: true,
                publicUrl: fallbackCloud,
                status: "connected"
            ))
        }
        return list
    }

    private var officialNode: RelayNodeItem {
        displayedNodes.first(where: { $0.isOfficial })
            ?? RelayNodeItem.defaultOfficialPlaceholder(enabled: false)
    }

    private var customNodes: [RelayNodeItem] {
        displayedNodes.filter { !$0.isOfficial }
    }

    private var activeEndpointKey: String? {
        NetworkStatus.normalizedEndpointKey(settings.serverURL?.absoluteString ?? settings.activeServerURL)
    }

    private var isActiveOnLan: Bool {
        guard let activeKey = activeEndpointKey,
              let lanKey = NetworkStatus.normalizedEndpointKey(settings.lanServerURL) else {
            return false
        }
        return activeKey == lanKey
    }

    private var activeLanLatencyMs: Int? {
        guard isActiveOnLan,
              let lan = settings.lanServerURL,
              let st = connectionManager.endpointStatus(for: lan),
              st.isReachable,
              st.latencyMs > 0 else {
            return nil
        }
        return max(1, Int(st.latencyMs.rounded()))
    }

    private func isNodeActive(_ node: RelayNodeItem) -> Bool {
        guard let activeKey = activeEndpointKey,
              let nodeURL = node.normalizedURLString,
              let nodeKey = NetworkStatus.normalizedEndpointKey(nodeURL) else {
            return false
        }
        return activeKey == nodeKey
    }

    private func isNodePinned(_ node: RelayNodeItem) -> Bool {
        guard let pinId = settings.pinnedRelayNodeId, !pinId.isEmpty else { return false }
        return pinId == node.id && node.enabled
    }

    private func latencyInfo(for node: RelayNodeItem) -> (text: String, color: Color) {
        if !node.enabled {
            return (String(localized: "已禁用"), .secondary)
        }
        guard let normURL = node.normalizedURLString else {
            if node.status == "error" {
                return (String(localized: "连接异常"), .red)
            }
            return (String(localized: "连接中..."), .orange)
        }
        if let st = connectionManager.endpointStatus(for: normURL) {
            if st.isReachable {
                let ms = max(1, Int(st.latencyMs.rounded()))
                return ("\(ms) ms", isNodeActive(node) ? .green : .secondary)
            }
            if let err = st.errorMessage, err.hasPrefix("HTTP ") {
                return (err, .red)
            }
            return (String(localized: "不可达"), .orange)
        }
        if isProbingAll || connectionManager.isProbing {
            return (String(localized: "测速中..."), .secondary)
        }
        return (String(localized: "待测速"), .secondary)
    }

    private func tunnelStatusBadge(for node: RelayNodeItem) -> (text: String, color: Color)? {
        if node.isLocalOnly {
            return (String(localized: "仅本机"), .orange)
        }
        if !node.enabled {
            return nil
        }
        switch node.status {
        case "connected":
            if node.isOfficial, let region = node.activeNodeId, !region.isEmpty {
                return (String(localized: "已连接 · \(region.uppercased())"), .green)
            }
            return (String(localized: "隧道已连"), .green)
        case "connecting":
            return (String(localized: "连接中..."), .orange)
        case "error":
            return (String(localized: "隧道异常"), .red)
        case "ready":
            return (String(localized: "直连入口"), .secondary)
        default:
            return nil
        }
    }

    var body: some View {
        Form {
            // MARK: - 1. 选路策略
            Section(
                header: Text("选路模式"),
                footer: Text("自动模式下优先使用局域网直连，离开局域网时并发测速所有已启用的中继节点并自动选择延迟最低的节点。点击节点右侧图钉可手动锁定。")
            ) {
                HStack(spacing: 10) {
                    if let pinned = settings.pinnedRelayNode {
                        Image(systemName: "pin.fill")
                            .foregroundColor(.indigo)
                            .font(.system(size: 15, weight: .semibold))
                        VStack(alignment: .leading, spacing: 2) {
                            Text("已手动锁定")
                                .font(.system(size: 15, weight: .semibold))
                            Text(pinned.displayTitle)
                                .font(.subheadline)
                                .foregroundColor(.secondary)
                        }
                        Spacer()
                        Button("恢复自动") {
                            setPinnedNode(nil)
                        }
                        .font(.system(size: 13, weight: .semibold))
                        .foregroundColor(.indigo)
                        .buttonStyle(.bordered)
                        .controlSize(.small)
                    } else {
                        Image(systemName: "bolt.horizontal.circle.fill")
                            .foregroundColor(.green)
                            .font(.system(size: 16, weight: .semibold))
                        VStack(alignment: .leading, spacing: 2) {
                            Text("自动选择最低延迟")
                                .font(.system(size: 15, weight: .semibold))
                            let enabledCount = displayedNodes.filter(\.enabled).count
                            if isActiveOnLan {
                                if let ms = activeLanLatencyMs {
                                    Text("已启用 \(enabledCount)/\(displayedNodes.count) 个节点 · 当前走局域网 \(ms)ms")
                                        .font(.caption)
                                        .foregroundColor(.green)
                                } else {
                                    Text("已启用 \(enabledCount)/\(displayedNodes.count) 个节点 · 当前走局域网直连")
                                        .font(.caption)
                                        .foregroundColor(.green)
                                }
                            } else {
                                Text("已启用 \(enabledCount)/\(displayedNodes.count) 个节点")
                                    .font(.caption)
                                    .foregroundColor(.secondary)
                            }
                        }
                        Spacer()
                    }
                }
                .padding(.vertical, 2)

                Button {
                    Task { await refreshAndProbeAll() }
                } label: {
                    HStack(spacing: 6) {
                        Spacer()
                        if isProbingAll || isLoading {
                            ProgressView()
                                .controlSize(.small)
                            Text("测速与同步中...")
                                .foregroundColor(.secondary)
                        } else {
                            Image(systemName: "speedometer")
                                .font(.system(size: 14, weight: .semibold))
                            Text("立即全部测速")
                                .fontWeight(.medium)
                        }
                        Spacer()
                    }
                    .foregroundColor(.indigo)
                }
                .disabled(isProbingAll || isLoading || settings.isDemoMode)
            }

            if let err = errorMessage, !err.isEmpty {
                Section {
                    HStack(spacing: 8) {
                        Image(systemName: "exclamationmark.triangle.fill")
                            .foregroundColor(.orange)
                        Text(err)
                            .font(.footnote)
                            .foregroundColor(.secondary)
                        Spacer()
                        Button {
                            errorMessage = nil
                        } label: {
                            Image(systemName: "xmark.circle.fill")
                                .foregroundColor(.secondary)
                        }
                        .buttonStyle(.plain)
                    }
                }
            }

            // MARK: - 2. 官方中继（保留项）
            Section(
                header: Text("官方中继（保留项）"),
                footer: Text("官方多地域中继作为内置保留节点不可删除。开启后电脑端网关会自动同时挂接官方节点池并参与最低延迟测速；关闭后零流量连接官方调度器。")
            ) {
                relayNodeRow(officialNode, editable: false)
            }

            // MARK: - 3. 自定义中继节点
            Section(
                header: Text("自定义中继节点"),
                footer: Text("统一管理所有自建节点与自定义直连入口（反代 / FRP / DDNS / IPv6 端口 / Tailscale）。点击节点左侧可编辑，右滑可删除。")
            ) {
                if customNodes.isEmpty {
                    Text("尚未添加自定义中继节点")
                        .font(.subheadline)
                        .foregroundColor(.secondary)
                } else {
                    ForEach(customNodes) { node in
                        relayNodeRow(node, editable: true)
                            .swipeActions(edge: .trailing, allowsFullSwipe: false) {
                                Button(role: .destructive) {
                                    Task { await deleteNode(node) }
                                } label: {
                                    Label("删除", systemImage: "trash")
                                }
                            }
                    }
                }

                Button {
                    editorTarget = .add
                } label: {
                    HStack(spacing: 6) {
                        Image(systemName: "plus.circle.fill")
                            .font(.system(size: 15, weight: .semibold))
                        Text("添加中继节点")
                            .fontWeight(.medium)
                    }
                    .foregroundColor(.indigo)
                }
                .disabled(settings.isDemoMode)
            }
        }
        .navigationTitle("中继节点管理")
        .navigationBarTitleDisplayMode(.inline)
        .task {
            _ = settings.migrateLegacyCustomServerURLIfNeeded()
            await refreshAndProbeAll()
        }
        .onDisappear {
            followUpPollTask?.cancel()
            followUpPollTask = nil
        }
        .sheet(item: $editorTarget) { target in
            RelayNodeEditorSheet(
                existingNode: target.existingNode,
                onSave: { name, kind, publicUrl, endpoint, token, enabled in
                    try await saveNodeFromEditor(
                        existing: target.existingNode,
                        name: name,
                        kind: kind,
                        publicUrl: publicUrl,
                        endpoint: endpoint,
                        token: token,
                        enabled: enabled
                    )
                },
                onDelete: target.existingNode.map { existing in
                    {
                        await deleteNode(existing)
                    }
                }
            )
        }
        .alert(
            "关闭当前唯一中继？",
            isPresented: Binding(
                get: { pendingDisableNode != nil },
                set: { if !$0 { pendingDisableNode = nil } }
            )
        ) {
            Button("取消", role: .cancel) {
                pendingDisableNode = nil
            }
            Button("确认关闭", role: .destructive) {
                if let target = pendingDisableNode {
                    pendingDisableNode = nil
                    Task { await performToggleNode(target, newValue: false) }
                }
            }
        } message: {
            Text("关闭当前唯一已启用的中继后，在移动网络下将暂时无法连接电脑端网关。")
        }
    }

    @ViewBuilder
    private func relayNodeRow(_ node: RelayNodeItem, editable: Bool) -> some View {
        let active = isNodeActive(node)
        let pinned = isNodePinned(node)
        let latency = latencyInfo(for: node)
        let tunnelBadge = tunnelStatusBadge(for: node)
        let isBusy = mutatingNodeIDs.contains(node.id)

        HStack(alignment: .center, spacing: 10) {
            if editable {
                Button {
                    editorTarget = .edit(node)
                } label: {
                    nodeInfoColumn(node: node, active: active, pinned: pinned, latency: latency, tunnelBadge: tunnelBadge)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
            } else {
                nodeInfoColumn(node: node, active: active, pinned: pinned, latency: latency, tunnelBadge: tunnelBadge)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }

            if node.enabled && node.normalizedURLString != nil {
                Button {
                    UIImpactFeedbackGenerator(style: .light).impactOccurred()
                    setPinnedNode(pinned ? nil : node.id)
                } label: {
                    Image(systemName: pinned ? "pin.fill" : "pin")
                        .font(.system(size: 13.5, weight: .semibold))
                        .foregroundColor(pinned ? .white : .secondary)
                        .frame(width: 30, height: 30)
                        .background(
                            Circle().fill(pinned ? Color.indigo : Color.secondary.opacity(0.12))
                        )
                }
                .buttonStyle(.plain)
                .accessibilityLabel(pinned ? String(localized: "取消锁定") : String(localized: "锁定此节点"))
            }

            if isBusy {
                ProgressView()
                    .controlSize(.small)
                    .frame(width: 51)
            } else {
                Toggle("", isOn: Binding(
                    get: { node.enabled },
                    set: { newVal in
                        handleToggleRequest(node, newValue: newVal)
                    }
                ))
                .labelsHidden()
                .disabled(settings.isDemoMode)
            }
        }
        .padding(.vertical, 3)
    }

    @ViewBuilder
    private func nodeInfoColumn(
        node: RelayNodeItem,
        active: Bool,
        pinned: Bool,
        latency: (text: String, color: Color),
        tunnelBadge: (text: String, color: Color)?
    ) -> some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack(spacing: 5) {
                Text(node.displayTitle)
                    .font(.system(size: 15, weight: .medium))
                    .foregroundColor(node.enabled ? .primary : .secondary)
                    .lineLimit(1)

                if node.isOfficial {
                    badgePill(String(localized: "保留"), color: .secondary)
                } else if node.isByoRelay {
                    badgePill(String(localized: "自建隧道"), color: .indigo)
                } else {
                    badgePill(String(localized: "直连入口"), color: .secondary)
                }

                if active {
                    badgePill(String(localized: "当前"), color: .green)
                }
                if pinned {
                    badgePill(String(localized: "已锁定"), color: .indigo)
                }
            }

            HStack(spacing: 6) {
                if !node.publicUrl.isEmpty {
                    Text(node.hostDisplay)
                        .font(.system(size: 12, design: .monospaced))
                        .foregroundColor(.secondary)
                        .lineLimit(1)
                        .truncationMode(.middle)
                } else if node.isOfficial {
                    Text(node.enabled ? String(localized: "正在分配官方节点...") : String(localized: "开启后自动分配多地域节点"))
                        .font(.caption)
                        .foregroundColor(.secondary)
                }
            }

            HStack(spacing: 8) {
                if let tunnelBadge {
                    Text(tunnelBadge.text)
                        .font(.system(size: 11, weight: .medium))
                        .foregroundColor(tunnelBadge.color)
                }
                Text(latency.text)
                    .font(.system(size: 11.5, weight: active ? .semibold : .regular, design: .monospaced))
                    .foregroundColor(latency.color)
                if let lastErr = node.lastError, !lastErr.isEmpty, node.enabled, node.status == "error" {
                    Text(lastErr)
                        .font(.system(size: 11))
                        .foregroundColor(.red)
                        .lineLimit(1)
                }
            }

            if node.isLocalOnly && settings.isPaired {
                Button {
                    Task { await promoteLocalNodeToGateway(node) }
                } label: {
                    Text("同步到电脑网关")
                        .font(.system(size: 11.5, weight: .semibold))
                        .foregroundColor(.indigo)
                }
                .buttonStyle(.plain)
                .padding(.top, 2)
            }
        }
    }

    private func badgePill(_ text: String, color: Color) -> some View {
        Text(text)
            .font(.system(size: 10, weight: .semibold))
            .foregroundColor(color)
            .padding(.horizontal, 5)
            .padding(.vertical, 1.5)
            .background(color.opacity(0.12))
            .clipShape(Capsule())
    }

    private func handleToggleRequest(_ node: RelayNodeItem, newValue: Bool) {
        if !newValue {
            let enabledOthers = displayedNodes.filter { $0.id != node.id && $0.enabled }
            let onCellular = !connectionManager.isDirectWifi
            if enabledOthers.isEmpty && onCellular && isNodeActive(node) {
                pendingDisableNode = node
                return
            }
        }
        Task { await performToggleNode(node, newValue: newValue) }
    }

    @MainActor
    private func performToggleNode(_ node: RelayNodeItem, newValue: Bool) async {
        errorMessage = nil
        if node.isLocalOnly {
            var next = settings.relayNodes
            if let idx = next.firstIndex(where: { $0.id == node.id }) {
                next[idx].enabled = newValue
                settings.relayNodes = next
            }
            if !newValue && settings.pinnedRelayNodeId == node.id {
                settings.pinnedRelayNodeId = nil
            }
            _ = await connectionManager.probeEndpoints(forceLanProbe: true)
            linkMonitor?.reconnect(onlyIfStarted: true)
            return
        }

        guard let baseURL = settings.serverURL else {
            errorMessage = String(localized: "当前未连接到电脑网关，无法同步开关状态")
            return
        }

        mutatingNodeIDs.insert(node.id)
        defer { mutatingNodeIDs.remove(node.id) }

        do {
            let snap = try await APIClient.shared.updateRelayNode(
                payload: RelayNodeUpsertPayload(id: node.id, enabled: newValue),
                baseURL: baseURL
            )
            settings.mergeGatewayRelayNodes(snap.nodes)
            if !newValue && settings.pinnedRelayNodeId == node.id {
                settings.pinnedRelayNodeId = nil
            }
            let prevActive = settings.activeServerURL
            _ = await connectionManager.probeEndpoints(forceLanProbe: true)
            if NetworkStatus.normalizedEndpointKey(prevActive) != NetworkStatus.normalizedEndpointKey(settings.activeServerURL) {
                linkMonitor?.reconnect(onlyIfStarted: true)
            }
            if newValue && (node.isOfficial || node.isByoRelay) {
                scheduleFollowUpSync(forNodeID: node.id)
            }
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    @MainActor
    private func setPinnedNode(_ id: String?) {
        settings.pinnedRelayNodeId = id
        if let id,
           let target = settings.relayNodes.first(where: { $0.id == id && $0.enabled }),
           let norm = target.normalizedURLString {
            // Switch activeServerURL optimistically right away so UI feedback is instantaneous.
            settings.activeServerURL = norm
        }
        Task { @MainActor in
            let prevActive = settings.activeServerURL
            _ = await connectionManager.probeEndpoints(forceLanProbe: true)
            if NetworkStatus.normalizedEndpointKey(prevActive) != NetworkStatus.normalizedEndpointKey(settings.activeServerURL) || id != nil {
                linkMonitor?.reconnect(onlyIfStarted: true)
            }
        }
    }

    @MainActor
    private func refreshAndProbeAll() async {
        guard settings.isPaired, !settings.isDemoMode else { return }
        isLoading = true
        isProbingAll = true
        defer {
            isLoading = false
            isProbingAll = false
        }
        _ = await connectionManager.syncRelayNodesFromGateway(triggerProbeIfChanged: false)
        let prevActive = settings.activeServerURL
        _ = await connectionManager.probeEndpoints(forceLanProbe: true)
        if NetworkStatus.normalizedEndpointKey(prevActive) != NetworkStatus.normalizedEndpointKey(settings.activeServerURL) {
            linkMonitor?.reconnect(onlyIfStarted: true)
        }
    }

    @MainActor
    private func scheduleFollowUpSync(forNodeID nodeID: String) {
        followUpPollTask?.cancel()
        followUpPollTask = Task { @MainActor [weak connectionManager] in
            let delaysNs: [UInt64] = [1_500_000_000, 2_500_000_000, 3_500_000_000]
            for d in delaysNs {
                try? await Task.sleep(nanoseconds: d)
                guard !Task.isCancelled else { return }
                guard let cm = connectionManager else { return }
                let synced = await cm.syncRelayNodesFromGateway(triggerProbeIfChanged: false)
                if synced {
                    _ = await cm.probeEndpoints(forceLanProbe: true)
                    if let cur = AppSettings.shared.relayNodes.first(where: { $0.id == nodeID }),
                       cur.status == "connected",
                       !cur.publicUrl.isEmpty {
                        return
                    }
                }
            }
        }
    }

    private func isOfflineTransportError(_ error: Error) -> Bool {
        if let apiErr = error as? APIError {
            switch apiErr {
            case .networkError:
                return true
            case .serverError(let code, _):
                return code == 502 || code == 503 || code == 504 || code == 530
            default:
                return false
            }
        }
        return (error as NSError).domain == NSURLErrorDomain
    }

    @MainActor
    private func saveNodeFromEditor(
        existing: RelayNodeItem?,
        name: String,
        kind: String,
        publicUrl: String,
        endpoint: String,
        token: String,
        enabled: Bool
    ) async throws {
        errorMessage = nil
        let cleanName = name.trimmingCharacters(in: .whitespacesAndNewlines)
        let cleanURL = publicUrl.trimmingCharacters(in: .whitespacesAndNewlines)
        let cleanEp = endpoint.trimmingCharacters(in: .whitespacesAndNewlines)
        let cleanTok = token.trimmingCharacters(in: .whitespacesAndNewlines)

        // Pre-validate direct_url locally for crisp immediate feedback.
        var normalizedDirectURL: String? = nil
        if kind == RelayNodeItem.kindDirectURL {
            guard let norm = AppSettings.normalize(raw: cleanURL)?.absoluteString.trimmingCharacters(in: CharacterSet(charactersIn: "/")),
                  let parsed = URL(string: norm),
                  let host = parsed.host, !host.isEmpty else {
                throw NSError(
                    domain: "RelayNodes",
                    code: -1,
                    userInfo: [NSLocalizedDescriptionKey: String(localized: "请输入有效的公网地址（例如 https://relay.example.com:20000）")]
                )
            }
            normalizedDirectURL = norm
        }

        let payload = RelayNodeUpsertPayload(
            id: existing?.id,
            name: cleanName.isEmpty ? nil : cleanName,
            kind: kind,
            publicUrl: (normalizedDirectURL ?? (cleanURL.isEmpty ? nil : cleanURL)),
            endpoint: kind == RelayNodeItem.kindByoRelay ? (cleanEp.isEmpty ? nil : cleanEp) : "",
            token: kind == RelayNodeItem.kindByoRelay ? (cleanTok.isEmpty ? nil : cleanTok) : "",
            enabled: enabled
        )

        if let baseURL = settings.serverURL {
            do {
                let snap: RelaysSnapshotResponse
                if let existing, !existing.isLocalOnly {
                    snap = try await APIClient.shared.updateRelayNode(payload: payload, baseURL: baseURL)
                } else {
                    snap = try await APIClient.shared.addRelayNode(payload: payload, baseURL: baseURL)
                    if let existing, existing.isLocalOnly {
                        settings.relayNodes.removeAll { $0.id == existing.id }
                    }
                }
                settings.mergeGatewayRelayNodes(snap.nodes)
                _ = await connectionManager.probeEndpoints(forceLanProbe: true)
                linkMonitor?.reconnect(onlyIfStarted: true)
                if enabled && kind == RelayNodeItem.kindByoRelay, let targetId = snap.node?.id ?? existing?.id {
                    scheduleFollowUpSync(forNodeID: targetId)
                }
                return
            } catch {
                // Only fall back to local-only storage when the gateway is genuinely unreachable (never swallow 400/403/409).
                if kind == RelayNodeItem.kindDirectURL,
                   isOfflineTransportError(error),
                   let norm = normalizedDirectURL {
                    saveLocalDirectNode(existing: existing, name: cleanName, normalizedURL: norm, enabled: enabled)
                    return
                }
                throw error
            }
        } else if kind == RelayNodeItem.kindDirectURL, let norm = normalizedDirectURL {
            saveLocalDirectNode(existing: existing, name: cleanName, normalizedURL: norm, enabled: enabled)
        } else {
            throw NSError(
                domain: "RelayNodes",
                code: -1,
                userInfo: [NSLocalizedDescriptionKey: String(localized: "配置自建 mgy-relay 隧道需要当前可连接到电脑端网关")]
            )
        }
    }

    @MainActor
    private func saveLocalDirectNode(existing: RelayNodeItem?, name: String, normalizedURL: String, enabled: Bool) {
        var next = settings.relayNodes
        if next.isEmpty {
            next = displayedNodes
        }
        let hostDisplay: String = {
            if let u = URL(string: normalizedURL), let h = u.host, !h.isEmpty {
                if let port = u.port, port != 443 && port != 80 { return "\(h):\(port)" }
                return h
            }
            return normalizedURL
        }()
        let item = RelayNodeItem(
            id: existing?.id ?? "local-\(UUID().uuidString.prefix(8).lowercased())",
            name: name.isEmpty ? hostDisplay : name,
            kind: RelayNodeItem.kindDirectURL,
            builtin: false,
            fromEnv: false,
            enabled: enabled,
            publicUrl: normalizedURL,
            status: enabled ? "ready" : "disabled",
            isLocalOnly: true
        )
        if let idx = next.firstIndex(where: { $0.id == item.id }) {
            next[idx] = item
        } else {
            next.append(item)
        }
        settings.relayNodes = next
        Task { @MainActor in
            _ = await connectionManager.probeEndpoints(forceLanProbe: true)
            linkMonitor?.reconnect(onlyIfStarted: true)
        }
    }

    @MainActor
    private func promoteLocalNodeToGateway(_ node: RelayNodeItem) async {
        guard let baseURL = settings.serverURL else { return }
        mutatingNodeIDs.insert(node.id)
        defer { mutatingNodeIDs.remove(node.id) }
        do {
            let snap = try await APIClient.shared.addRelayNode(
                payload: RelayNodeUpsertPayload(
                    name: node.name,
                    kind: RelayNodeItem.kindDirectURL,
                    publicUrl: node.publicUrl,
                    enabled: node.enabled
                ),
                baseURL: baseURL
            )
            let wasPinned = (settings.pinnedRelayNodeId == node.id)
            settings.relayNodes.removeAll { $0.id == node.id }
            settings.mergeGatewayRelayNodes(snap.nodes)
            if wasPinned, let newID = snap.node?.id {
                settings.pinnedRelayNodeId = newID
            }
        } catch APIError.serverError(let statusCode, _) where statusCode == 409 {
            settings.relayNodes.removeAll { $0.id == node.id }
            _ = await connectionManager.syncRelayNodesFromGateway(triggerProbeIfChanged: false)
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    @MainActor
    private func deleteNode(_ node: RelayNodeItem) async {
        guard !node.isOfficial else { return }
        errorMessage = nil
        if node.isLocalOnly {
            settings.relayNodes.removeAll { $0.id == node.id }
            if settings.pinnedRelayNodeId == node.id {
                settings.pinnedRelayNodeId = nil
            }
            _ = await connectionManager.probeEndpoints(forceLanProbe: true)
            return
        }
        guard let baseURL = settings.serverURL else {
            errorMessage = String(localized: "当前未连接到电脑网关，无法删除节点")
            return
        }
        mutatingNodeIDs.insert(node.id)
        defer { mutatingNodeIDs.remove(node.id) }
        do {
            let snap = try await APIClient.shared.deleteRelayNode(id: node.id, baseURL: baseURL)
            settings.mergeGatewayRelayNodes(snap.nodes)
            if settings.pinnedRelayNodeId == node.id {
                settings.pinnedRelayNodeId = nil
            }
            _ = await connectionManager.probeEndpoints(forceLanProbe: true)
            linkMonitor?.reconnect(onlyIfStarted: true)
        } catch {
            errorMessage = error.localizedDescription
        }
    }
}

private struct RelayNodeEditorSheet: View {
    let existingNode: RelayNodeItem?
    let onSave: (String, String, String, String, String, Bool) async throws -> Void
    let onDelete: (() async -> Void)?

    @Environment(\.dismiss) private var dismiss
    @State private var selectedKind: String
    @State private var name: String
    @State private var publicUrl: String
    @State private var enabled: Bool
    @State private var endpoint: String
    @State private var token: String
    @State private var isSaving: Bool = false
    @State private var errorText: String? = nil
    @State private var pasteHint: String? = nil

    init(
        existingNode: RelayNodeItem?,
        onSave: @escaping (String, String, String, String, String, Bool) async throws -> Void,
        onDelete: (() async -> Void)?
    ) {
        self.existingNode = existingNode
        self.onSave = onSave
        self.onDelete = onDelete
        _selectedKind = State(initialValue: existingNode?.isByoRelay == true ? RelayNodeItem.kindByoRelay : RelayNodeItem.kindDirectURL)
        _name = State(initialValue: existingNode?.name ?? "")
        _publicUrl = State(initialValue: existingNode?.publicUrl ?? "")
        _enabled = State(initialValue: existingNode?.enabled ?? true)
        _endpoint = State(initialValue: existingNode?.endpoint ?? "")
        _token = State(initialValue: "")
    }

    private var isByoMode: Bool {
        selectedKind == RelayNodeItem.kindByoRelay
    }

    private var validationHint: String? {
        let cleanURL = publicUrl.trimmingCharacters(in: .whitespacesAndNewlines)
        let cleanEp = endpoint.trimmingCharacters(in: .whitespacesAndNewlines)
        let cleanTok = token.trimmingCharacters(in: .whitespacesAndNewlines)
        if isByoMode {
            if cleanEp.isEmpty {
                return String(localized: "请填写控制端地址（如 wss://ctl.example.com/_mgy_tunnel）")
            }
            if cleanTok.isEmpty && existingNode?.hasToken != true {
                return String(localized: "请填写 mgy-relay 签发的接入令牌（mgyr1.xxxx）")
            }
            return nil
        } else {
            if cleanURL.isEmpty {
                return String(localized: "请填写节点公网地址（如 https://relay.example.com:20000）")
            }
            return nil
        }
    }

    private var canSubmit: Bool {
        !isSaving && validationHint == nil
    }

    var body: some View {
        NavigationStack {
            Form {
                Section(
                    header: Text("节点类型"),
                    footer: Text(
                        isByoMode
                            ? String(localized: "独立部署的 mgy-relay 服务器：保存后电脑端网关免重启自动热建立/热停止反向隧道。")
                            : String(localized: "反代 / FRP HTTP / DDNS / IPv6 端口 / Tailscale 等直连入口：只需填写可访问地址即可参与最低延迟测速与锁定。")
                    )
                ) {
                    Picker("节点类型", selection: $selectedKind) {
                        Text("直连入口").tag(RelayNodeItem.kindDirectURL)
                        Text("自建隧道").tag(RelayNodeItem.kindByoRelay)
                    }
                    .pickerStyle(.segmented)
                }

                Section(header: Text("节点配置")) {
                    TextField("节点名称（选填，如 家中直连 / 香港 VPS）", text: $name)
                        .autocorrectionDisabled()

                    if isByoMode {
                        TextField("控制端地址（如 wss://ctl.example.com/_mgy_tunnel）", text: $endpoint)
                            .font(.system(size: 13, design: .monospaced))
                            .textInputAutocapitalization(.never)
                            .autocorrectionDisabled()
                            .keyboardType(.URL)

                        SecureField(
                            existingNode?.hasToken == true
                                ? String(localized: "接入令牌已保存（留空保持不变）")
                                : String(localized: "接入令牌（mgyr1.xxxx）"),
                            text: $token
                        )
                        .font(.system(size: 13, design: .monospaced))
                        .textInputAutocapitalization(.never)
                        .autocorrectionDisabled()

                        TextField("公网入口 URL（选填，留空从 Token 自动推导）", text: $publicUrl)
                            .font(.system(size: 13, design: .monospaced))
                            .textInputAutocapitalization(.never)
                            .autocorrectionDisabled()
                            .keyboardType(.URL)

                        Button {
                            pasteEnvSnippetFromClipboard()
                        } label: {
                            HStack(spacing: 6) {
                                Image(systemName: "doc.on.clipboard")
                                    .font(.system(size: 13.5, weight: .medium))
                                Text("从剪贴板粘贴 .env 配置自动填充")
                                    .font(.subheadline)
                            }
                            .foregroundColor(.indigo)
                        }

                        if let pasteHint, !pasteHint.isEmpty {
                            Text(pasteHint)
                                .font(.caption)
                                .foregroundColor(.secondary)
                        }
                    } else {
                        TextField("节点地址（如 https://host:20000 或 http://100.x.x.x:58900）", text: $publicUrl)
                            .font(.system(size: 13.5, design: .monospaced))
                            .textInputAutocapitalization(.never)
                            .autocorrectionDisabled()
                            .keyboardType(.URL)
                    }

                    Toggle("启用此节点", isOn: $enabled)
                }

                if let err = errorText, !err.isEmpty {
                    Section {
                        Text(err)
                            .font(.footnote)
                            .foregroundColor(.red)
                    }
                } else if let hint = validationHint {
                    Section {
                        Text(hint)
                            .font(.caption)
                            .foregroundColor(.secondary)
                    }
                }

                if let onDelete, existingNode != nil {
                    Section {
                        Button(role: .destructive) {
                            Task {
                                await onDelete()
                                dismiss()
                            }
                        } label: {
                            HStack {
                                Spacer()
                                Text("删除此节点")
                                Spacer()
                            }
                        }
                    }
                }
            }
            .navigationTitle(existingNode == nil ? String(localized: "添加中继节点") : String(localized: "编辑中继节点"))
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("取消") { dismiss() }
                }
                ToolbarItem(placement: .confirmationAction) {
                    Button {
                        Task { await submit() }
                    } label: {
                        if isSaving {
                            ProgressView().controlSize(.small)
                        } else {
                            Text("保存").fontWeight(.semibold)
                        }
                    }
                    .disabled(!canSubmit)
                }
            }
        }
    }

    private func pasteEnvSnippetFromClipboard() {
        guard let raw = UIPasteboard.general.string?.trimmingCharacters(in: .whitespacesAndNewlines), !raw.isEmpty else {
            pasteHint = String(localized: "剪贴板为空")
            return
        }
        var matched = 0
        for line in raw.components(separatedBy: .newlines) {
            let trimmed = line.trimmingCharacters(in: .whitespaces)
            if trimmed.isEmpty || trimmed.hasPrefix("#") { continue }
            guard let eq = trimmed.firstIndex(of: "=") else { continue }
            let key = String(trimmed[..<eq]).trimmingCharacters(in: .whitespaces)
            var val = String(trimmed[trimmed.index(after: eq)...]).trimmingCharacters(in: .whitespaces)
            val = val.trimmingCharacters(in: CharacterSet(charactersIn: "\"'`"))
            switch key {
            case "MGY_CUSTOM_RELAY_ENDPOINT":
                if !val.isEmpty { endpoint = val; matched += 1 }
            case "MGY_CUSTOM_RELAY_TOKEN":
                if !val.isEmpty { token = val; matched += 1 }
            case "MGY_CUSTOM_RELAY_PUBLIC_URL":
                if !val.isEmpty { publicUrl = val; matched += 1 }
            default:
                break
            }
        }
        if matched > 0 {
            pasteHint = String(localized: "已自动填入 \(matched) 项配置")
        } else if raw.hasPrefix("mgyr1.") {
            token = raw
            pasteHint = String(localized: "已填入接入令牌")
        } else {
            pasteHint = String(localized: "未识别到 MGY_CUSTOM_RELAY_* 环境变量")
        }
    }

    @MainActor
    private func submit() async {
        isSaving = true
        errorText = nil
        defer { isSaving = false }
        do {
            try await onSave(name, selectedKind, publicUrl, endpoint, token, enabled)
            dismiss()
        } catch {
            errorText = error.localizedDescription
        }
    }
}
