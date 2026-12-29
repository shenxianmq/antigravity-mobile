import SwiftUI
import Observation

public struct AgyPlusPromptItem: Codable, Identifiable, Equatable, Sendable {
    public let id: String
    public let name: String
    public let category: String
    public let content: String
    public let action: String
    public let note: String?
    public let createdAt: Int64?
    public let updatedAt: Int64?
    public let lastUsedAt: Int64?
}

public struct AgyPlusPromptsResponse: Codable, Equatable, Sendable {
    public let version: Int
    public let available: Bool
    public let categories: [String]
    public let items: [AgyPlusPromptItem]
    public let updatedAt: Int64?
    public let error: String?
}

@MainActor
@Observable
public final class AgyPlusPromptsStore {
    public static let shared = AgyPlusPromptsStore()
    private static let cacheKey = "mgy_agy_plus_prompts_v1"

    public private(set) var available: Bool = false
    public private(set) var categories: [String] = []
    public private(set) var items: [AgyPlusPromptItem] = []
    public private(set) var isLoading: Bool = false
    public private(set) var errorMessage: String?

    private init() {
        if let cached = Self.loadCache() {
            self.available = cached.available
            self.categories = cached.categories
            self.items = cached.items
        }
    }

    private static func loadCache() -> AgyPlusPromptsResponse? {
        guard let data = UserDefaults.standard.data(forKey: cacheKey) else { return nil }
        return try? JSONDecoder().decode(AgyPlusPromptsResponse.self, from: data)
    }

    private static func saveCache(_ resp: AgyPlusPromptsResponse) {
        if let data = try? JSONEncoder().encode(resp) {
            UserDefaults.standard.set(data, forKey: cacheKey)
        }
    }

    public func refresh() async {
        guard let baseURL = AppSettings.shared.serverURL else { return }
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }
        do {
            let resp = try await APIClient.shared.fetchAgyPlusPrompts(baseURL: baseURL)
            self.available = resp.available
            self.categories = resp.categories
            self.items = resp.items
            if let err = resp.error, !err.isEmpty {
                self.errorMessage = err
            }
            Self.saveCache(resp)
        } catch {
            if items.isEmpty {
                self.errorMessage = error.localizedDescription
            }
        }
    }

    public func recordUse(id: String) async {
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        // 乐观更新本地 lastUsedAt，立即在「最近使用」置顶
        var updatedLocal = false
        self.items = self.items.map { item in
            guard item.id == id else { return item }
            updatedLocal = true
            return AgyPlusPromptItem(
                id: item.id,
                name: item.name,
                category: item.category,
                content: item.content,
                action: item.action,
                note: item.note,
                createdAt: item.createdAt,
                updatedAt: item.updatedAt,
                lastUsedAt: nowMs
            )
        }
        if updatedLocal {
            Self.saveCache(AgyPlusPromptsResponse(
                version: 1,
                available: available,
                categories: categories,
                items: items,
                updatedAt: nowMs,
                error: nil
            ))
        }
        guard let baseURL = AppSettings.shared.serverURL else { return }
        if let resp = try? await APIClient.shared.recordAgyPlusPromptUse(id: id, baseURL: baseURL) {
            self.available = resp.available
            self.categories = resp.categories
            self.items = resp.items
            Self.saveCache(resp)
        }
    }
}

private struct PromptsScaleButtonStyle: ButtonStyle {
    var pressedScale: CGFloat = 0.97

    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .scaleEffect(configuration.isPressed ? pressedScale : 1.0)
            .animation(.easeOut(duration: 0.12), value: configuration.isPressed)
    }
}

public struct PromptsChipButton: View {
    let onTap: () -> Void

    public init(onTap: @escaping () -> Void) {
        self.onTap = onTap
    }

    public var body: some View {
        Button {
            UIImpactFeedbackGenerator(style: .light).impactOccurred()
            onTap()
        } label: {
            Text("锦囊")
                .font(.system(size: 13, weight: .medium))
                .foregroundColor(.primary)
                .padding(.horizontal, 14)
                .frame(height: 32)
                .background(Color(uiColor: .secondarySystemBackground))
                .clipShape(RoundedRectangle(cornerRadius: 10, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: 10, style: .continuous)
                        .stroke(Color.secondary.opacity(0.25), lineWidth: 1)
                )
        }
        .buttonStyle(PromptsScaleButtonStyle(pressedScale: 0.96))
    }
}

private enum PromptsTabSelection: Equatable {
    case recent
    case all
    case category(String)
}

public struct AgyPlusPromptsSheet: View {
    @Environment(\.dismiss) private var dismiss
    @State private var store = AgyPlusPromptsStore.shared
    @State private var selectedTab: PromptsTabSelection = .recent
    @State private var userPickedTab: Bool = false
    @State private var searchText: String = ""

    let onSelectPrompt: (AgyPlusPromptItem) -> Void

    public init(onSelectPrompt: @escaping (AgyPlusPromptItem) -> Void) {
        self.onSelectPrompt = onSelectPrompt
    }

    private var recentItems: [AgyPlusPromptItem] {
        store.items
            .filter { ($0.lastUsedAt ?? 0) > 0 }
            .sorted { ($0.lastUsedAt ?? 0) > ($1.lastUsedAt ?? 0) }
    }

    private var filteredItems: [AgyPlusPromptItem] {
        let q = searchText.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let baseList: [AgyPlusPromptItem]
        switch selectedTab {
        case .recent:
            let recent = recentItems
            if q.isEmpty { return recent }
            let unvisited = store.items.filter { ($0.lastUsedAt ?? 0) <= 0 }
            baseList = recent + unvisited
        case .all:
            baseList = store.items
        case .category(let cat):
            baseList = store.items.filter { $0.category == cat }
        }
        guard !q.isEmpty else { return baseList }

        let isScopedCategory: Bool
        if case .category = selectedTab {
            isScopedCategory = true
        } else {
            isScopedCategory = false
        }

        var nameHits: [AgyPlusPromptItem] = []
        var metaHits: [AgyPlusPromptItem] = []
        var contentHits: [AgyPlusPromptItem] = []
        var categoryFallbackHits: [AgyPlusPromptItem] = []
        for item in baseList {
            if item.name.lowercased().contains(q) {
                nameHits.append(item)
                continue
            }
            let noteHit = item.note?.lowercased().contains(q) ?? false
            let catHit = item.category.lowercased().contains(q)
            if noteHit || (!isScopedCategory && catHit) {
                metaHits.append(item)
                continue
            }
            if item.content.lowercased().contains(q) {
                contentHits.append(item)
                continue
            }
            if isScopedCategory && catHit {
                categoryFallbackHits.append(item)
            }
        }
        return nameHits + metaHits + contentHits + categoryFallbackHits
    }

    public var body: some View {
        NavigationStack {
            VStack(spacing: 0) {
                categoryTabsBar
                Divider()
                contentList
            }
            .background(Color(uiColor: .systemGroupedBackground))
            .navigationTitle("锦囊")
            .navigationBarTitleDisplayMode(.inline)
            .searchable(text: $searchText, placement: .navigationBarDrawer(displayMode: .always), prompt: "搜索锦囊名称、场景或正文")
            .toolbar {
                ToolbarItem(placement: .topBarLeading) {
                    Button {
                        Task { await store.refresh() }
                    } label: {
                        if store.isLoading {
                            ProgressView()
                                .controlSize(.small)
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
                selectedTab = recentItems.isEmpty ? .all : .recent
                await store.refresh()
                if !userPickedTab {
                    selectedTab = recentItems.isEmpty ? .all : .recent
                } else if case .category(let cat) = selectedTab, !store.categories.contains(cat) {
                    selectedTab = .all
                }
            }
        }
    }

    private var categoryTabsBar: some View {
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: 8) {
                categoryPill(title: "最近使用 (\(recentItems.count))", isSelected: selectedTab == .recent) {
                    selectedTab = .recent
                    userPickedTab = true
                }
                categoryPill(title: "全部 (\(store.items.count))", isSelected: selectedTab == .all) {
                    selectedTab = .all
                    userPickedTab = true
                }
                ForEach(store.categories, id: \.self) { cat in
                    let count = store.items.filter { $0.category == cat }.count
                    categoryPill(title: "\(cat) (\(count))", isSelected: selectedTab == .category(cat)) {
                        selectedTab = .category(cat)
                        userPickedTab = true
                    }
                }
            }
            .padding(.horizontal, 14)
            .padding(.vertical, 10)
        }
        .background(Color(uiColor: .systemBackground))
    }

    private func categoryPill(title: String, isSelected: Bool, action: @escaping () -> Void) -> some View {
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
        .buttonStyle(PromptsScaleButtonStyle(pressedScale: 0.96))
    }

    @ViewBuilder
    private var contentList: some View {
        if store.isLoading && store.items.isEmpty {
            VStack(spacing: 12) {
                Spacer()
                ProgressView()
                Text("正在同步桌面端锦囊…")
                    .font(.subheadline)
                    .foregroundColor(.secondary)
                Spacer()
            }
            .frame(maxWidth: .infinity)
        } else if let err = store.errorMessage, store.items.isEmpty {
            VStack(spacing: 10) {
                Spacer()
                Text(err)
                    .font(.subheadline)
                    .foregroundColor(.secondary)
                    .multilineTextAlignment(.center)
                    .padding(.horizontal, 24)
                Spacer()
            }
            .frame(maxWidth: .infinity)
        } else if !store.available && store.items.isEmpty {
            VStack(spacing: 10) {
                Spacer()
                Text("未在宿主 Mac 找到 AGY Plus 锦囊文件（prompts.json）。")
                    .font(.subheadline)
                    .foregroundColor(.secondary)
                    .multilineTextAlignment(.center)
                    .padding(.horizontal, 24)
                Spacer()
            }
            .frame(maxWidth: .infinity)
        } else if filteredItems.isEmpty {
            VStack(spacing: 10) {
                Spacer()
                Text(searchText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty && selectedTab == .recent
                     ? "用过锦囊后会出现在这里"
                     : "当前分类或搜索词下没有匹配的锦囊。")
                    .font(.subheadline)
                    .foregroundColor(.secondary)
                Spacer()
            }
            .frame(maxWidth: .infinity)
        } else {
            ScrollView {
                LazyVStack(spacing: 10) {
                    ForEach(filteredItems) { item in
                        Button {
                            UIImpactFeedbackGenerator(style: .light).impactOccurred()
                            let usedId = item.id
                            Task { await AgyPlusPromptsStore.shared.recordUse(id: usedId) }
                            dismiss()
                            onSelectPrompt(item)
                        } label: {
                            VStack(alignment: .leading, spacing: 6) {
                                HStack(alignment: .firstTextBaseline, spacing: 8) {
                                    Text(item.name)
                                        .font(.system(size: 15, weight: .semibold))
                                        .foregroundColor(.primary)
                                        .lineLimit(1)
                                    Spacer(minLength: 4)
                                    Text(item.category)
                                        .font(.system(size: 11, weight: .medium))
                                        .foregroundColor(.secondary)
                                        .padding(.horizontal, 8)
                                        .padding(.vertical, 2)
                                        .background(Color(uiColor: .tertiarySystemFill))
                                        .clipShape(Capsule())
                                }
                                if let note = item.note, !note.isEmpty {
                                    Text(note)
                                        .font(.system(size: 12.5))
                                        .foregroundColor(.accentColor)
                                        .lineLimit(2)
                                        .multilineTextAlignment(.leading)
                                }
                                Text(item.content)
                                    .font(.system(size: 13))
                                    .foregroundColor(.secondary)
                                    .lineLimit(2)
                                    .multilineTextAlignment(.leading)
                            }
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .padding(.horizontal, 14)
                            .padding(.vertical, 12)
                            .background(Color(uiColor: .secondarySystemGroupedBackground))
                            .clipShape(RoundedRectangle(cornerRadius: 12, style: .continuous))
                        }
                        .buttonStyle(PromptsScaleButtonStyle(pressedScale: 0.985))
                    }
                }
                .padding(.horizontal, 14)
                .padding(.vertical, 12)
            }
        }
    }
}
