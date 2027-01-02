import SwiftUI
import Observation

public struct AgyPlusNoteItem: Codable, Identifiable, Equatable, Sendable {
    public let id: String
    public let content: String
    public let pinned: Bool?
    public let workspace: String?
    public let conversationId: String?
    public let createdAt: Int64
    public let updatedAt: Int64
    public let usedAt: Int64?

    public var isPinned: Bool { pinned == true }
    public var isArchived: Bool { (usedAt ?? 0) > 0 }
}

public struct AgyPlusNotesSettings: Codable, Equatable, Sendable {
    public let autoArchiveOnUse: Bool

    public init(autoArchiveOnUse: Bool = true) {
        self.autoArchiveOnUse = autoArchiveOnUse
    }
}

public struct AgyPlusNotesResponse: Codable, Equatable, Sendable {
    public let version: Int
    public let available: Bool
    public let settings: AgyPlusNotesSettings
    public let activeCount: Int
    public let archivedCount: Int
    public let items: [AgyPlusNoteItem]
    public let updatedAt: Int64?
    public let error: String?
}

public struct AgyPlusNoteActionRequest: Encodable, Sendable {
    public let action: String
    public let id: String?
    public let content: String?
    public let pinned: Bool?
    public let status: String?
    public let archive: Bool?
    public let autoArchiveOnUse: Bool?

    public init(
        action: String,
        id: String? = nil,
        content: String? = nil,
        pinned: Bool? = nil,
        status: String? = nil,
        archive: Bool? = nil,
        autoArchiveOnUse: Bool? = nil
    ) {
        self.action = action
        self.id = id
        self.content = content
        self.pinned = pinned
        self.status = status
        self.archive = archive
        self.autoArchiveOnUse = autoArchiveOnUse
    }
}

@MainActor
@Observable
public final class AgyPlusNotesStore {
    public static let shared = AgyPlusNotesStore()
    private static let cacheKey = "mgy_agy_plus_notes_v1"

    public private(set) var available: Bool = true
    public private(set) var settings: AgyPlusNotesSettings = AgyPlusNotesSettings(autoArchiveOnUse: true)
    public private(set) var items: [AgyPlusNoteItem] = []
    public private(set) var activeCount: Int = 0
    public private(set) var archivedCount: Int = 0
    public private(set) var isLoading: Bool = false
    public private(set) var errorMessage: String?
    private var lastRefreshAt: Date?

    private init() {
        if let cached = Self.loadCache() {
            apply(cached)
        }
    }

    private static func loadCache() -> AgyPlusNotesResponse? {
        guard let data = UserDefaults.standard.data(forKey: cacheKey) else { return nil }
        return try? JSONDecoder().decode(AgyPlusNotesResponse.self, from: data)
    }

    private static func saveCache(_ resp: AgyPlusNotesResponse) {
        if let data = try? JSONEncoder().encode(resp) {
            UserDefaults.standard.set(data, forKey: cacheKey)
        }
    }

    private func apply(_ resp: AgyPlusNotesResponse) {
        self.available = resp.available
        self.settings = resp.settings
        self.items = resp.items
        self.activeCount = resp.activeCount
        self.archivedCount = resp.archivedCount
        if let err = resp.error, !err.isEmpty {
            self.errorMessage = err
        } else {
            self.errorMessage = nil
        }
        Self.saveCache(resp)
    }

    public func refreshIfStale(maxAge: TimeInterval = 5) async {
        if let last = lastRefreshAt, Date().timeIntervalSince(last) < maxAge {
            return
        }
        await refresh()
    }

    public func refresh() async {
        guard let baseURL = AppSettings.shared.serverURL else { return }
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }
        do {
            let resp = try await APIClient.shared.fetchAgyPlusNotes(baseURL: baseURL)
            lastRefreshAt = Date()
            apply(resp)
        } catch {
            if items.isEmpty {
                errorMessage = error.localizedDescription
            }
        }
    }

    @discardableResult
    public func addNote(content: String, workspace: String? = nil, conversationId: String? = nil) async -> Bool {
        let trimmed = content.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty, let baseURL = AppSettings.shared.serverURL else { return false }
        errorMessage = nil
        do {
            let resp = try await APIClient.shared.addAgyPlusNote(
                content: trimmed,
                workspace: workspace,
                conversationId: conversationId,
                baseURL: baseURL
            )
            lastRefreshAt = Date()
            apply(resp)
            return true
        } catch {
            errorMessage = error.localizedDescription
            return false
        }
    }

    @discardableResult
    public func performAction(_ req: AgyPlusNoteActionRequest) async -> Bool {
        guard let baseURL = AppSettings.shared.serverURL else { return false }
        errorMessage = nil
        do {
            let resp = try await APIClient.shared.performAgyPlusNoteAction(req, baseURL: baseURL)
            lastRefreshAt = Date()
            apply(resp)
            return true
        } catch {
            errorMessage = error.localizedDescription
            return false
        }
    }
}

private struct NotesScaleButtonStyle: ButtonStyle {
    var pressedScale: CGFloat = 0.96

    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .scaleEffect(configuration.isPressed ? pressedScale : 1.0)
            .animation(.easeOut(duration: 0.12), value: configuration.isPressed)
    }
}

public struct NotesChipButton: View {
    let onTap: () -> Void
    private var store = AgyPlusNotesStore.shared

    public init(onTap: @escaping () -> Void) {
        self.onTap = onTap
    }

    public var body: some View {
        let count = store.activeCount
        Button {
            UIImpactFeedbackGenerator(style: .light).impactOccurred()
            onTap()
        } label: {
            HStack(spacing: 5) {
                Text("素笺")
                    .font(.system(size: 13, weight: .medium))
                    .foregroundColor(.primary)
                if count > 0 {
                    Text(count > 99 ? "99+" : "\(count)")
                        .font(.system(size: 10.5, weight: .semibold).monospacedDigit())
                        .foregroundColor(.white)
                        .padding(.horizontal, 5)
                        .frame(minWidth: 16, minHeight: 16)
                        .background(Color(red: 0.784, green: 0.353, blue: 0.278))
                        .clipShape(Capsule())
                }
            }
            .padding(.horizontal, count > 0 ? 11 : 14)
            .frame(height: 32)
            .background(Color(uiColor: .secondarySystemBackground))
            .clipShape(RoundedRectangle(cornerRadius: 10, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: 10, style: .continuous)
                    .stroke(
                        count > 0
                            ? Color(red: 0.784, green: 0.353, blue: 0.278).opacity(0.45)
                            : Color.secondary.opacity(0.25),
                        lineWidth: 1
                    )
            )
        }
        .buttonStyle(NotesScaleButtonStyle(pressedScale: 0.96))
        .task {
            await AgyPlusNotesStore.shared.refreshIfStale()
        }
    }
}

private enum NotesTabSelection: Equatable {
    case active
    case archived
}

public struct AgyPlusNotesSheet: View {
    @Environment(\.dismiss) private var dismiss
    @State private var store = AgyPlusNotesStore.shared
    @State private var selectedTab: NotesTabSelection = .active
    @State private var searchText: String = ""
    @State private var draftInput: String = ""
    @State private var isSubmitting: Bool = false
    @State private var editingItemId: String? = nil
    @State private var editingText: String = ""

    let currentMainDraft: String
    let workspaceName: String?
    let conversationId: String?
    let onCaptureMainDraft: () -> Void
    let onSelectNote: (AgyPlusNoteItem, Bool) -> Void

    public init(
        currentMainDraft: String = "",
        workspaceName: String? = nil,
        conversationId: String? = nil,
        onCaptureMainDraft: @escaping () -> Void = {},
        onSelectNote: @escaping (AgyPlusNoteItem, Bool) -> Void
    ) {
        self.currentMainDraft = currentMainDraft
        self.workspaceName = workspaceName
        self.conversationId = conversationId
        self.onCaptureMainDraft = onCaptureMainDraft
        self.onSelectNote = onSelectNote
    }

    private var accentVermilion: Color {
        Color(red: 0.784, green: 0.353, blue: 0.278)
    }

    private var filteredItems: [AgyPlusNoteItem] {
        let base = store.items.filter { selectedTab == .archived ? $0.isArchived : !$0.isArchived }
        let q = searchText.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard !q.isEmpty else { return base }
        return base.filter {
            $0.content.lowercased().contains(q) || ($0.workspace?.lowercased().contains(q) ?? false)
        }
    }

    private func formatRelativeTime(_ tsMs: Int64) -> String {
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        let diffSec = max(0, (nowMs - tsMs) / 1000)
        if diffSec < 60 { return "刚刚" }
        if diffSec < 3600 { return "\(diffSec / 60)分钟前" }
        if diffSec < 86400 { return "\(diffSec / 3600)小时前" }
        return "\(diffSec / 86400)天前"
    }

    public var body: some View {
        NavigationStack {
            VStack(spacing: 0) {
                composerSection
                Divider()
                tabsBar
                Divider()
                contentList
            }
            .background(Color(uiColor: .systemGroupedBackground))
            .navigationTitle("素笺")
            .navigationBarTitleDisplayMode(.inline)
            .searchable(text: $searchText, placement: .navigationBarDrawer(displayMode: .always), prompt: "筛选素笺内容或项目")
            .toolbar {
                ToolbarItem(placement: .topBarLeading) {
                    Button {
                        Task { await store.refresh() }
                    } label: {
                        if store.isLoading {
                            ProgressView().controlSize(.small)
                        } else {
                            Text("刷新")
                        }
                    }
                    .disabled(store.isLoading)
                }
                ToolbarItem(placement: .topBarTrailing) {
                    Button("完成") {
                        dismiss()
                    }
                    .fontWeight(.semibold)
                }
            }
            .task {
                await store.refresh()
            }
        }
    }

    private var composerSection: some View {
        let trimmedMain = currentMainDraft.trimmingCharacters(in: .whitespacesAndNewlines)
        let autoArchive = store.settings.autoArchiveOnUse
        return VStack(spacing: 8) {
            TextField("记下新想法，活干完顺手取用…", text: $draftInput, axis: .vertical)
                .lineLimit(2...5)
                .font(.system(size: 14.5))
                .padding(.horizontal, 12)
                .padding(.vertical, 9)
                .background(Color(uiColor: .secondarySystemBackground))
                .clipShape(RoundedRectangle(cornerRadius: 11, style: .continuous))

            HStack(spacing: 8) {
                if !trimmedMain.isEmpty {
                    Button {
                        UIImpactFeedbackGenerator(style: .light).impactOccurred()
                        Task {
                            let ok = await store.addNote(
                                content: trimmedMain,
                                workspace: workspaceName,
                                conversationId: conversationId
                            )
                            if ok {
                                selectedTab = .active
                                onCaptureMainDraft()
                            }
                        }
                    } label: {
                        Label("收草稿", systemImage: "tray.and.arrow.down")
                            .font(.system(size: 12, weight: .medium))
                            .foregroundColor(.primary)
                            .padding(.horizontal, 10)
                            .padding(.vertical, 5)
                            .background(Color(uiColor: .secondarySystemBackground))
                            .clipShape(Capsule())
                    }
                    .buttonStyle(NotesScaleButtonStyle(pressedScale: 0.96))
                }

                Button {
                    UIImpactFeedbackGenerator(style: .light).impactOccurred()
                    let next = !autoArchive
                    Task {
                        await store.performAction(AgyPlusNoteActionRequest(action: "set_settings", autoArchiveOnUse: next))
                    }
                } label: {
                    HStack(spacing: 5) {
                        Circle()
                            .fill(autoArchive ? accentVermilion : Color.secondary.opacity(0.45))
                            .frame(width: 6, height: 6)
                        Text(autoArchive ? "用后即清：开" : "用后即清：关")
                            .font(.system(size: 12, weight: .medium))
                            .foregroundColor(autoArchive ? accentVermilion : .secondary)
                    }
                    .padding(.horizontal, 10)
                    .padding(.vertical, 5)
                    .background(autoArchive ? accentVermilion.opacity(0.12) : Color(uiColor: .secondarySystemBackground))
                    .clipShape(Capsule())
                }
                .buttonStyle(NotesScaleButtonStyle(pressedScale: 0.96))

                Spacer(minLength: 4)

                Button {
                    submitDraft()
                } label: {
                    Text(isSubmitting ? "存入中…" : "存入")
                        .font(.system(size: 13, weight: .semibold))
                        .foregroundColor(.white)
                        .padding(.horizontal, 14)
                        .padding(.vertical, 6)
                        .background(draftInput.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || isSubmitting
                                    ? accentVermilion.opacity(0.4)
                                    : accentVermilion)
                        .clipShape(Capsule())
                }
                .buttonStyle(NotesScaleButtonStyle(pressedScale: 0.96))
                .disabled(draftInput.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || isSubmitting)
            }

            if let err = store.errorMessage, !err.isEmpty {
                Text(err)
                    .font(.caption)
                    .foregroundColor(.red)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 10)
        .background(Color(uiColor: .systemBackground))
    }

    private func submitDraft() {
        let text = draftInput.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !text.isEmpty, !isSubmitting else { return }
        UIImpactFeedbackGenerator(style: .light).impactOccurred()
        isSubmitting = true
        Task {
            let ok = await store.addNote(
                content: text,
                workspace: workspaceName,
                conversationId: conversationId
            )
            isSubmitting = false
            if ok {
                draftInput = ""
                selectedTab = .active
            }
        }
    }

    private var tabsBar: some View {
        HStack(spacing: 8) {
            tabPill(title: "待用 (\(store.activeCount))", isSelected: selectedTab == .active) {
                selectedTab = .active
                editingItemId = nil
            }
            tabPill(title: "已用 (\(store.archivedCount))", isSelected: selectedTab == .archived) {
                selectedTab = .archived
                editingItemId = nil
            }
            Spacer()
            if selectedTab == .archived && store.archivedCount > 0 {
                Button("清空已用") {
                    UIImpactFeedbackGenerator(style: .light).impactOccurred()
                    Task {
                        await store.performAction(AgyPlusNoteActionRequest(action: "clear_archived"))
                    }
                }
                .font(.system(size: 12.5, weight: .medium))
                .foregroundColor(.red)
            }
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 9)
        .background(Color(uiColor: .systemBackground))
    }

    private func tabPill(title: String, isSelected: Bool, action: @escaping () -> Void) -> some View {
        Button {
            UIImpactFeedbackGenerator(style: .light).impactOccurred()
            action()
        } label: {
            Text(title)
                .font(.system(size: 13, weight: isSelected ? .semibold : .medium))
                .foregroundColor(isSelected ? .white : .primary)
                .padding(.horizontal, 12)
                .padding(.vertical, 6)
                .background(isSelected ? Color.accentColor : Color(uiColor: .secondarySystemBackground))
                .clipShape(Capsule())
        }
        .buttonStyle(NotesScaleButtonStyle(pressedScale: 0.96))
    }

    @ViewBuilder
    private var contentList: some View {
        if store.isLoading && store.items.isEmpty {
            VStack(spacing: 12) {
                Spacer()
                ProgressView()
                Text("正在同步桌面端素笺…")
                    .font(.subheadline)
                    .foregroundColor(.secondary)
                Spacer()
            }
            .frame(maxWidth: .infinity)
        } else if filteredItems.isEmpty {
            VStack(spacing: 10) {
                Spacer()
                Text(
                    !searchText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
                        ? "没有匹配的素笺"
                        : (selectedTab == .archived
                           ? "已用区还是空的"
                           : "随手记下新点子，活干完点一下就填进输入框")
                )
                .font(.subheadline)
                .foregroundColor(.secondary)
                .multilineTextAlignment(.center)
                .padding(.horizontal, 24)
                Spacer()
            }
            .frame(maxWidth: .infinity)
        } else {
            ScrollView {
                LazyVStack(spacing: 10) {
                    ForEach(filteredItems) { item in
                        noteCard(item)
                    }
                }
                .padding(.horizontal, 14)
                .padding(.vertical, 12)
            }
        }
    }

    @ViewBuilder
    private func noteCard(_ item: AgyPlusNoteItem) -> some View {
        if editingItemId == item.id {
            VStack(alignment: .leading, spacing: 8) {
                TextField("编辑素笺内容", text: $editingText, axis: .vertical)
                    .lineLimit(2...6)
                    .font(.system(size: 14))
                    .padding(8)
                    .background(Color(uiColor: .tertiarySystemBackground))
                    .clipShape(RoundedRectangle(cornerRadius: 8, style: .continuous))
                HStack {
                    Spacer()
                    Button("取消") {
                        editingItemId = nil
                        editingText = ""
                    }
                    .font(.system(size: 13))
                    .foregroundColor(.secondary)
                    Button("保存") {
                        let next = editingText.trimmingCharacters(in: .whitespacesAndNewlines)
                        guard !next.isEmpty else { return }
                        editingItemId = nil
                        editingText = ""
                        Task {
                            await store.performAction(AgyPlusNoteActionRequest(action: "update", id: item.id, content: next))
                        }
                    }
                    .font(.system(size: 13, weight: .semibold))
                    .foregroundColor(accentVermilion)
                }
            }
            .padding(12)
            .background(Color(uiColor: .secondarySystemGroupedBackground))
            .clipShape(RoundedRectangle(cornerRadius: 12, style: .continuous))
        } else {
            VStack(alignment: .leading, spacing: 8) {
                Text(item.content)
                    .font(.system(size: 14.5))
                    .foregroundColor(item.isArchived ? .secondary : .primary)
                    .multilineTextAlignment(.leading)
                    .lineLimit(4)
                    .truncationMode(.tail)
                    .frame(maxWidth: .infinity, alignment: .leading)

                HStack(spacing: 6) {
                    if item.isPinned && !item.isArchived {
                        Text("置顶")
                            .font(.system(size: 11, weight: .semibold))
                            .foregroundColor(accentVermilion)
                    }
                    if let ws = item.workspace, !ws.isEmpty {
                        Text(ws)
                            .font(.system(size: 11, weight: .medium))
                            .foregroundColor(.secondary)
                            .padding(.horizontal, 6)
                            .padding(.vertical, 2)
                            .background(Color(uiColor: .tertiarySystemFill))
                            .clipShape(Capsule())
                    }
                    Text(formatRelativeTime(item.usedAt ?? item.createdAt))
                        .font(.system(size: 11))
                        .foregroundColor(.secondary)
                    Spacer(minLength: 4)

                    if !item.isArchived {
                        miniActionButton("直发") {
                            useAndDismiss(item, shouldSend: true)
                        }
                        miniActionButton(item.isPinned ? "取消置顶" : "置顶") {
                            Task {
                                await store.performAction(AgyPlusNoteActionRequest(action: "update", id: item.id, pinned: !item.isPinned))
                            }
                        }
                        miniActionButton("编辑") {
                            editingItemId = item.id
                            editingText = item.content
                        }
                        miniActionButton("已用") {
                            Task {
                                await store.performAction(AgyPlusNoteActionRequest(action: "archive", id: item.id))
                            }
                        }
                    } else {
                        miniActionButton("放回") {
                            Task {
                                await store.performAction(AgyPlusNoteActionRequest(action: "restore", id: item.id))
                            }
                        }
                        miniActionButton("删除", danger: true) {
                            Task {
                                await store.performAction(AgyPlusNoteActionRequest(action: "delete", id: item.id))
                            }
                        }
                    }
                }
            }
            .padding(.horizontal, 14)
            .padding(.vertical, 12)
            .background(Color(uiColor: .secondarySystemGroupedBackground))
            .clipShape(RoundedRectangle(cornerRadius: 12, style: .continuous))
            .contentShape(RoundedRectangle(cornerRadius: 12, style: .continuous))
            .onTapGesture {
                useAndDismiss(item, shouldSend: false)
            }
        }
    }

    private func miniActionButton(_ title: String, danger: Bool = false, action: @escaping () -> Void) -> some View {
        Button {
            UIImpactFeedbackGenerator(style: .light).impactOccurred()
            action()
        } label: {
            Text(title)
                .font(.system(size: 11.5, weight: .medium))
                .foregroundColor(danger ? .red : .secondary)
                .padding(.horizontal, 7)
                .padding(.vertical, 3)
                .background(Color(uiColor: .tertiarySystemFill))
                .clipShape(RoundedRectangle(cornerRadius: 6, style: .continuous))
        }
        .buttonStyle(NotesScaleButtonStyle(pressedScale: 0.96))
    }

    private func useAndDismiss(_ item: AgyPlusNoteItem, shouldSend: Bool) {
        UIImpactFeedbackGenerator(style: .light).impactOccurred()
        if !item.isArchived && store.settings.autoArchiveOnUse {
            Task {
                await AgyPlusNotesStore.shared.performAction(
                    AgyPlusNoteActionRequest(action: "use", id: item.id, archive: true)
                )
            }
        }
        dismiss()
        onSelectNote(item, shouldSend)
    }
}
