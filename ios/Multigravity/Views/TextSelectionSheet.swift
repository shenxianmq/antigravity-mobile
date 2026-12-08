import SwiftUI
import UIKit

// MARK: - Q1-A In-Place Smart Chunk/Word Selection + 1-Tap Native Free Select

struct InlineSelectionChunk: Identifiable, Equatable {
    let id: Int
    let text: String
    let isCode: Bool
}

enum InlineSelectionGranularity: Int, CaseIterable {
    case sentence
    case word
    case free

    var title: String {
        switch self {
        case .sentence: return String(localized: "按句段")
        case .word: return String(localized: "按词块")
        case .free: return String(localized: "自由拖选")
        }
    }
}

enum InlineSelectionTokenizer {
    private static let atomicPattern = #"(https?://[^\s"'<>()]+|/(?:[A-Za-z0-9._~-]+/)+[A-Za-z0-9._~-]+|`[^`\n]+`)"#
    private static let atomicRegex = try? NSRegularExpression(pattern: atomicPattern)
    private static let commandPrefixes = ["$ ", "docker ", "git ", "npm ", "pnpm ", "go ", "make ", "curl ", "python ", "python3 ", "export ", "cd ", "kubectl ", "xcodebuild "]

    static func tokenize(_ rawText: String, granularity: InlineSelectionGranularity) -> [InlineSelectionChunk] {
        let normalized = rawText.replacingOccurrences(of: "\r\n", with: "\n").trimmingCharacters(in: .whitespacesAndNewlines)
        guard !normalized.isEmpty else { return [] }
        var result: [InlineSelectionChunk] = []
        var nextId = 0

        func appendChunk(_ piece: String, isCode: Bool) {
            let trimmed = piece.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !trimmed.isEmpty else { return }
            result.append(InlineSelectionChunk(id: nextId, text: trimmed, isCode: isCode))
            nextId += 1
        }

        func splitProse(_ prose: String) {
            let trimmed = prose.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !trimmed.isEmpty else { return }
            if granularity == .word {
                let separators = CharacterSet(charactersIn: "，。！？；：、,.!?;: \t")
                var buffer = ""
                for scalar in trimmed.unicodeScalars {
                    buffer.unicodeScalars.append(scalar)
                    if separators.contains(scalar) {
                        appendChunk(buffer, isCode: false)
                        buffer = ""
                    }
                }
                if !buffer.isEmpty { appendChunk(buffer, isCode: false) }
            } else {
                let endPunct = CharacterSet(charactersIn: "。！？.!?")
                var buffer = ""
                for scalar in trimmed.unicodeScalars {
                    buffer.unicodeScalars.append(scalar)
                    if endPunct.contains(scalar) {
                        appendChunk(buffer, isCode: false)
                        buffer = ""
                    }
                }
                if !buffer.isEmpty { appendChunk(buffer, isCode: false) }
            }
        }

        for rawLine in normalized.components(separatedBy: "\n") {
            let line = rawLine.trimmingCharacters(in: .whitespaces)
            guard !line.isEmpty else { continue }
            if commandPrefixes.contains(where: { line.hasPrefix($0) }) {
                appendChunk(line, isCode: true)
                continue
            }
            guard let regex = atomicRegex else {
                splitProse(line)
                continue
            }
            let nsLine = line as NSString
            let matches = regex.matches(in: line, range: NSRange(location: 0, length: nsLine.length))
            if matches.isEmpty {
                splitProse(line)
                continue
            }
            var cursor = 0
            for m in matches {
                if m.range.location > cursor {
                    let before = nsLine.substring(with: NSRange(location: cursor, length: m.range.location - cursor))
                    splitProse(before)
                }
                var tok = nsLine.substring(with: m.range)
                if tok.hasPrefix("`") && tok.hasSuffix("`") && tok.count >= 2 {
                    tok = String(tok.dropFirst().dropLast())
                }
                appendChunk(tok, isCode: true)
                cursor = m.range.location + m.range.length
            }
            if cursor < nsLine.length {
                let tail = nsLine.substring(from: cursor)
                splitProse(tail)
            }
        }
        return result
    }
}

/// Pure SwiftUI wrapping flow layout for tappable selection chips (iOS 16+ / 18+ compatible).
struct InlineSelectionFlowLayout: Layout {
    var spacing: CGFloat = 6

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let maxWidth = proposal.width ?? 320
        var x: CGFloat = 0
        var y: CGFloat = 0
        var rowHeight: CGFloat = 0
        for view in subviews {
            let size = view.sizeThatFits(ProposedViewSize(width: maxWidth, height: nil))
            if x > 0 && x + size.width > maxWidth {
                x = 0
                y += rowHeight + spacing
                rowHeight = 0
            }
            rowHeight = max(rowHeight, size.height)
            x += size.width + spacing
        }
        return CGSize(width: maxWidth, height: y + rowHeight)
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        var x = bounds.minX
        var y = bounds.minY
        var rowHeight: CGFloat = 0
        for view in subviews {
            let size = view.sizeThatFits(ProposedViewSize(width: bounds.width, height: nil))
            if x > bounds.minX && x + size.width > bounds.maxX {
                x = bounds.minX
                y += rowHeight + spacing
                rowHeight = 0
            }
            view.place(at: CGPoint(x: x, y: y), proposal: ProposedViewSize(width: min(size.width, bounds.width), height: size.height))
            rowHeight = max(rowHeight, size.height)
            x += size.width + spacing
        }
    }
}

/// In-place smart chunk/word selection mode replacing full-screen modal TextSelectionSheet.
/// Mounts native UITextView ONLY when user explicitly switches to "自由拖选", keeping normal
/// chat browsing 100% free of iOS 26 full-screen swipe-back conflicts.
struct InlineMessageSelectionView: View {
    let content: String
    let isUserBubble: Bool
    let onDone: () -> Void

    @State private var granularity: InlineSelectionGranularity = .sentence
    @State private var selectedIds: Set<Int> = []
    @State private var freeSelectedText: String = ""

    private var chunks: [InlineSelectionChunk] {
        granularity == .free ? [] : InlineSelectionTokenizer.tokenize(content, granularity: granularity)
    }

    private var selectedOrderedChunks: [InlineSelectionChunk] {
        chunks.filter { selectedIds.contains($0.id) }
    }

    private var selectedCharCount: Int {
        selectedOrderedChunks.reduce(0) { $0 + $1.text.count }
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            // Mode segmented control
            HStack(spacing: 8) {
                HStack(spacing: 2) {
                    ForEach(InlineSelectionGranularity.allCases, id: \.self) { mode in
                        Button {
                            UIImpactFeedbackGenerator(style: .light).impactOccurred()
                            granularity = mode
                            selectedIds.removeAll()
                        } label: {
                            Text(mode.title)
                                .font(.system(size: 11.5, weight: granularity == mode ? .semibold : .medium))
                                .foregroundStyle(granularity == mode ? Color.primary : Color.secondary)
                                .padding(.horizontal, 8)
                                .padding(.vertical, 5)
                                .background(
                                    granularity == mode
                                        ? AnyShapeStyle(Color(uiColor: .systemBackground))
                                        : AnyShapeStyle(Color.clear),
                                    in: RoundedRectangle(cornerRadius: 7, style: .continuous)
                                )
                        }
                        .buttonStyle(.plain)
                    }
                }
                .padding(2)
                .background(Color(uiColor: .tertiarySystemFill), in: RoundedRectangle(cornerRadius: 9, style: .continuous))

                Spacer(minLength: 4)

                Button {
                    onDone()
                } label: {
                    Image(systemName: "xmark.circle.fill")
                        .font(.system(size: 17))
                        .foregroundStyle(.secondary)
                }
                .buttonStyle(.plain)
                .accessibilityLabel(String(localized: "完成"))
            }

            if granularity == .free {
                SelectableTextViewRepresentable(
                    text: content,
                    fontSize: 15 * AppSettings.shared.fontSizeScale.bodyScale,
                    onSelectionChanged: { sel in
                        freeSelectedText = sel
                    }
                )
                .frame(minHeight: 110, maxHeight: 280)
                .background(Color(uiColor: .systemBackground), in: RoundedRectangle(cornerRadius: 10, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: 10, style: .continuous)
                        .stroke(Color.accentColor.opacity(0.55), lineWidth: 1)
                )
            } else {
                InlineSelectionFlowLayout(spacing: 6) {
                    ForEach(chunks) { chunk in
                        let isSelected = selectedIds.contains(chunk.id)
                        Button {
                            UIImpactFeedbackGenerator(style: .light).impactOccurred()
                            if isSelected {
                                selectedIds.remove(chunk.id)
                            } else {
                                selectedIds.insert(chunk.id)
                            }
                        } label: {
                            Text(chunk.text)
                                .font(chunk.isCode ? .system(size: 12, design: .monospaced) : .system(size: 13.5))
                                .foregroundStyle(chunk.isCode ? Color.accentColor : Color.primary)
                                .multilineTextAlignment(.leading)
                                .fixedSize(horizontal: false, vertical: true)
                                .padding(.horizontal, 9)
                                .padding(.vertical, 6)
                                .background(
                                    isSelected
                                        ? Color.accentColor.opacity(0.20)
                                        : Color(uiColor: .tertiarySystemBackground),
                                    in: RoundedRectangle(cornerRadius: 9, style: .continuous)
                                )
                                .overlay(
                                    RoundedRectangle(cornerRadius: 9, style: .continuous)
                                        .stroke(
                                            isSelected ? Color.accentColor : Color.primary.opacity(0.10),
                                            lineWidth: isSelected ? 1.2 : 0.6
                                        )
                                )
                        }
                        .buttonStyle(.plain)
                    }
                }
            }

            Divider()

            HStack(spacing: 8) {
                Group {
                    if granularity == .free {
                        Text(String(localized: "长按拖动选择文字"))
                    } else if selectedOrderedChunks.isEmpty {
                        Text(String(localized: "轻点词块或路径多选"))
                    } else {
                        Text("\(selectedOrderedChunks.count) 项 · \(selectedCharCount) 字")
                            .monospacedDigit()
                    }
                }
                .font(.system(size: 11.5, weight: .medium))
                .foregroundStyle(.secondary)
                .lineLimit(1)

                Spacer(minLength: 4)

                if granularity != .free {
                    Button {
                        if selectedIds.count == chunks.count {
                            selectedIds.removeAll()
                        } else {
                            selectedIds = Set(chunks.map(\.id))
                        }
                    } label: {
                        Text(selectedIds.count == chunks.count ? String(localized: "清空") : String(localized: "全选"))
                            .font(.system(size: 12, weight: .semibold))
                            .foregroundStyle(.primary)
                            .padding(.horizontal, 10)
                            .padding(.vertical, 6)
                            .background(Color(uiColor: .tertiarySystemFill), in: Capsule())
                    }
                    .buttonStyle(.plain)
                }

                Button {
                    copySelection()
                } label: {
                    Text(String(localized: "复制选中"))
                        .font(.system(size: 12, weight: .semibold))
                        .foregroundStyle(.white)
                        .padding(.horizontal, 12)
                        .padding(.vertical, 6)
                        .background(Color.accentColor, in: Capsule())
                }
                .buttonStyle(.plain)
            }
        }
        .padding(12)
        .background(Color(uiColor: .secondarySystemBackground), in: RoundedRectangle(cornerRadius: 16, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: 16, style: .continuous)
                .stroke(Color.accentColor.opacity(0.65), lineWidth: 1.4)
        )
    }

    private func copySelection() {
        let text: String
        if granularity == .free {
            let trimmed = freeSelectedText.trimmingCharacters(in: .whitespacesAndNewlines)
            text = trimmed.isEmpty ? content : trimmed
        } else {
            let joined = selectedOrderedChunks.map(\.text).joined(separator: "\n")
            guard !joined.isEmpty else {
                UINotificationFeedbackGenerator().notificationOccurred(.warning)
                return
            }
            text = joined
        }
        let formatted = text.hasSuffix("\n") ? text : "\(text)\n"
        UIPasteboard.general.string = formatted
        UINotificationFeedbackGenerator().notificationOccurred(.success)
        CopiedHUD.show(String(localized: "已复制选中文本"))
        onDone()
    }
}

// MARK: - Selectable UITextView Representable (Mounted ONLY while in Free-Select Mode)

struct SelectableTextViewRepresentable: UIViewRepresentable {
    let text: String
    var fontSize: CGFloat = 15.0
    var onSelectionChanged: ((String) -> Void)? = nil

    func makeCoordinator() -> Coordinator {
        Coordinator(onSelectionChanged: onSelectionChanged)
    }

    func makeUIView(context: Context) -> CustomSelectableTextView {
        let textView = CustomSelectableTextView()
        textView.delegate = context.coordinator
        textView.isEditable = false
        textView.isSelectable = true
        textView.isScrollEnabled = true
        textView.alwaysBounceVertical = true
        textView.backgroundColor = .clear
        textView.font = .systemFont(ofSize: fontSize)
        textView.textColor = .label
        textView.tintColor = .systemBlue
        textView.textContainerInset = UIEdgeInsets(top: 10, left: 10, bottom: 12, right: 10)
        textView.text = text
        return textView
    }

    func updateUIView(_ uiView: CustomSelectableTextView, context: Context) {
        context.coordinator.onSelectionChanged = onSelectionChanged
        if uiView.text != text {
            uiView.text = text
        }
        if uiView.font?.pointSize != fontSize {
            uiView.font = .systemFont(ofSize: fontSize)
        }
    }

    final class Coordinator: NSObject, UITextViewDelegate {
        var onSelectionChanged: ((String) -> Void)?
        init(onSelectionChanged: ((String) -> Void)?) {
            self.onSelectionChanged = onSelectionChanged
        }
        func textViewDidChangeSelection(_ textView: UITextView) {
            if let range = textView.selectedTextRange,
               let selected = textView.text(in: range) {
                onSelectionChanged?(selected)
            } else {
                onSelectionChanged?("")
            }
        }
    }
}

final class CustomSelectableTextView: UITextView {
    override func copy(_ sender: Any?) {
        guard let selectedRange = selectedTextRange,
              let selectedText = text(in: selectedRange),
              !selectedText.isEmpty else {
            super.copy(sender)
            return
        }
        let formatted = selectedText.hasSuffix("\n") ? selectedText : "\(selectedText)\n"
        UIPasteboard.general.string = formatted
        UINotificationFeedbackGenerator().notificationOccurred(.success)
        CopiedHUD.show(String(localized: "已复制选中文本"))
    }
}

/// Sheet wrapper presenting the smart chunk/word/free-drag selector (`InlineMessageSelectionView`).
public struct TextSelectionSheet: View {
    let title: String
    let content: String
    @Environment(\.dismiss) private var dismiss

    public init(title: String, content: String) {
        self.title = title
        self.content = content
    }

    public var body: some View {
        NavigationStack {
            ScrollView {
                InlineMessageSelectionView(
                    content: content,
                    isUserBubble: false,
                    onDone: { dismiss() }
                )
                .padding(.horizontal, 16)
                .padding(.vertical, 12)
            }
            .navigationTitle(title.isEmpty ? String(localized: "选择文本") : title)
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .topBarTrailing) {
                    Button(String(localized: "完成")) {
                        dismiss()
                    }
                }
            }
        }
    }
}
