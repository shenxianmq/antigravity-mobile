import SwiftUI

struct SmartRouteTriageOverlayView: View {
    let viewModel: ChatViewModel
    let onOpenManualWorkspaceSheet: () -> Void
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    private let accentBlue = Color(red: 0.039, green: 0.518, blue: 1.0) // #0A84FF
    private let accentGreen = Color(red: 0.188, green: 0.820, blue: 0.345) // #30D158
    private let accentOrange = Color(red: 1.0, green: 0.624, blue: 0.039) // #FF9F0A

    var body: some View {
        let state = viewModel.smartRouteState
        ScrollView {
            VStack(alignment: .leading, spacing: 12) {
                switch state.phase {
                case .idle:
                    idleHeroCard
                case .analyzing:
                    analyzingCard
                case .autoCountdown3s:
                    auto3sCard(state: state)
                case .disambiguating10s, .paused:
                    disambiguatingCard(state: state)
                case .manualPick:
                    manualPickCard(state: state)
                case .committing, .transitioning:
                    committingCard
                }
            }
            .padding(.horizontal, 16)
            .padding(.top, 18)
            .padding(.bottom, 24)
            .frame(maxWidth: 580)
            .frame(maxWidth: .infinity)
        }
        .scrollDismissesKeyboard(.interactively)
        .simultaneousGesture(
            DragGesture(minimumDistance: 6)
                .onChanged { _ in
                    if state.phase == .disambiguating10s {
                        viewModel.pauseSmartRouteCountdown()
                    }
                }
        )
        .animation(reduceMotion ? nil : .spring(response: 0.30, dampingFraction: 0.86), value: state.phase)
    }

    private var idleHeroCard: some View {
        VStack(alignment: .leading, spacing: 11) {
            HStack(spacing: 10) {
                ZStack {
                    RoundedRectangle(cornerRadius: 10, style: .continuous)
                        .fill(accentBlue.opacity(0.15))
                        .frame(width: 34, height: 34)
                    Image(systemName: "sparkles")
                        .font(.system(size: 15, weight: .semibold))
                        .foregroundStyle(accentBlue)
                }
                Text(String(localized: "智能新建对话"))
                    .font(.system(size: 15.5, weight: .semibold))
                    .foregroundStyle(.primary)
            }
            Text(String(localized: "无需预先选择工作区，输入需求或添加附件后点击发送，将自动匹配最佳工作区或近期对话。"))
                .font(.system(size: 13))
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)

            Button {
                UIImpactFeedbackGenerator(style: .light).impactOccurred()
                onOpenManualWorkspaceSheet()
            } label: {
                HStack(spacing: 5) {
                    Image(systemName: "folder")
                        .font(.system(size: 12, weight: .medium))
                    Text(String(localized: "手动选工作区…"))
                        .font(.system(size: 12.5, weight: .medium))
                }
                .padding(.horizontal, 12)
                .padding(.vertical, 7)
                .background(Color.primary.opacity(0.07), in: RoundedRectangle(cornerRadius: 9, style: .continuous))
            }
            .buttonStyle(.plain)
        }
        .padding(16)
        .background(.regularMaterial, in: RoundedRectangle(cornerRadius: 14, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: 14, style: .continuous)
                .stroke(Color.primary.opacity(0.10), lineWidth: 0.8)
        )
    }

    private var analyzingCard: some View {
        VStack(alignment: .leading, spacing: 14) {
            HStack(spacing: 10) {
                ProgressView()
                Text(String(localized: "正在查找合适的工作区与对话…"))
                    .font(.system(size: 14, weight: .medium))
                    .foregroundStyle(.primary)
            }
            HStack(spacing: 8) {
                Spacer()
                Button(String(localized: "手动选工作区…")) {
                    viewModel.switchSmartRouteToManualPick()
                }
                .font(.system(size: 12.5, weight: .medium))
                .padding(.horizontal, 11)
                .padding(.vertical, 7)
                .background(Color.primary.opacity(0.08), in: RoundedRectangle(cornerRadius: 9, style: .continuous))
                .buttonStyle(.plain)

                Button(String(localized: "取消 / 返回编辑")) {
                    viewModel.cancelSmartRouteToEdit()
                }
                .font(.system(size: 12.5, weight: .medium))
                .padding(.horizontal, 11)
                .padding(.vertical, 7)
                .background(Color.primary.opacity(0.08), in: RoundedRectangle(cornerRadius: 9, style: .continuous))
                .buttonStyle(.plain)
            }
        }
        .padding(16)
        .background(.regularMaterial, in: RoundedRectangle(cornerRadius: 14, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: 14, style: .continuous)
                .stroke(Color.primary.opacity(0.10), lineWidth: 0.8)
        )
    }

    private func auto3sCard(state: SmartRouteTriageState) -> some View {
        VStack(alignment: .leading, spacing: 12) {
            Text(String(localized: "\(state.countdownDisplaySeconds)s 后自动进入"))
                .font(.system(size: 12.5, weight: .semibold).monospacedDigit())
                .foregroundStyle(accentBlue)

            countdownProgressBar(progress: state.countdownProgress)

            if let top = state.candidates.first {
                candidateCard(top, index: 0, isDisambiguate: false)
            }

            HStack(spacing: 8) {
                Button(String(localized: "取消 / 返回编辑")) {
                    viewModel.cancelSmartRouteToEdit()
                }
                .font(.system(size: 12.5, weight: .medium))
                .padding(.horizontal, 11)
                .padding(.vertical, 8)
                .background(Color.primary.opacity(0.08), in: RoundedRectangle(cornerRadius: 9, style: .continuous))
                .buttonStyle(.plain)

                Spacer()

                Button(String(localized: "改选 / 暂停")) {
                    viewModel.pauseSmartRouteCountdown(expandWorkspaces: true)
                }
                .font(.system(size: 12.5, weight: .medium))
                .padding(.horizontal, 11)
                .padding(.vertical, 8)
                .background(Color.primary.opacity(0.08), in: RoundedRectangle(cornerRadius: 9, style: .continuous))
                .buttonStyle(.plain)

                Button {
                    if let top = state.candidates.first {
                        Task { await viewModel.commitSmartRouteCandidate(top) }
                    }
                } label: {
                    Text(String(localized: "立即跳转"))
                        .font(.system(size: 12.5, weight: .semibold))
                        .foregroundStyle(.white)
                        .padding(.horizontal, 13)
                        .padding(.vertical, 8)
                        .background(accentBlue, in: RoundedRectangle(cornerRadius: 9, style: .continuous))
                }
                .buttonStyle(.plain)
            }
        }
        .padding(16)
        .background(.regularMaterial, in: RoundedRectangle(cornerRadius: 14, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: 14, style: .continuous)
                .stroke(Color.primary.opacity(0.10), lineWidth: 0.8)
        )
    }

    private func disambiguatingCard(state: SmartRouteTriageState) -> some View {
        let isCounting = state.phase == .disambiguating10s
        return VStack(alignment: .leading, spacing: 11) {
            HStack {
                Text(
                    isCounting
                        ? String(localized: "\(state.countdownDisplaySeconds)s 后自动选择第 1 项")
                        : String(localized: "倒计时已暂停，请选择目标工作区或对话")
                )
                .font(.system(size: 12.5, weight: .semibold).monospacedDigit())
                .foregroundStyle(isCounting ? accentBlue : .secondary)

                Spacer()

                if isCounting {
                    Button(String(localized: "改选 / 暂停")) {
                        viewModel.pauseSmartRouteCountdown(expandWorkspaces: false)
                    }
                    .font(.system(size: 11.5, weight: .medium))
                    .padding(.horizontal, 9)
                    .padding(.vertical, 5)
                    .background(Color.primary.opacity(0.08), in: RoundedRectangle(cornerRadius: 8, style: .continuous))
                    .buttonStyle(.plain)
                }
            }

            if isCounting {
                countdownProgressBar(progress: state.countdownProgress)
            }

            VStack(spacing: 8) {
                ForEach(Array(state.candidates.enumerated()), id: \.element.id) { idx, cand in
                    candidateCard(cand, index: idx, isDisambiguate: true)
                }
            }

            HStack {
                Button {
                    viewModel.pauseSmartRouteCountdown(expandWorkspaces: !state.showAllWorkspaces)
                    if !state.showAllWorkspaces {
                        state.showAllWorkspaces = true
                    }
                } label: {
                    HStack(spacing: 5) {
                        Image(systemName: "folder")
                            .font(.system(size: 12))
                        Text(String(localized: "其他工作区…"))
                            .font(.system(size: 12.5, weight: .medium))
                    }
                    .padding(.horizontal, 11)
                    .padding(.vertical, 7)
                    .background(Color.primary.opacity(0.08), in: RoundedRectangle(cornerRadius: 9, style: .continuous))
                }
                .buttonStyle(.plain)

                Spacer()

                Button(String(localized: "取消 / 返回编辑")) {
                    viewModel.cancelSmartRouteToEdit()
                }
                .font(.system(size: 12.5, weight: .medium))
                .padding(.horizontal, 11)
                .padding(.vertical, 7)
                .background(Color.primary.opacity(0.08), in: RoundedRectangle(cornerRadius: 9, style: .continuous))
                .buttonStyle(.plain)
            }

            if state.showAllWorkspaces {
                workspacePickerSection(state: state)
            }
        }
        .padding(16)
        .background(.regularMaterial, in: RoundedRectangle(cornerRadius: 14, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: 14, style: .continuous)
                .stroke(Color.primary.opacity(0.10), lineWidth: 0.8)
        )
    }

    private func manualPickCard(state: SmartRouteTriageState) -> some View {
        VStack(alignment: .leading, spacing: 11) {
            Text(String(localized: "倒计时已暂停，请选择目标工作区或对话"))
                .font(.system(size: 13, weight: .semibold))
                .foregroundStyle(.secondary)

            workspacePickerSection(state: state)

            HStack {
                Spacer()
                Button(String(localized: "取消 / 返回编辑")) {
                    viewModel.cancelSmartRouteToEdit()
                }
                .font(.system(size: 12.5, weight: .medium))
                .padding(.horizontal, 11)
                .padding(.vertical, 7)
                .background(Color.primary.opacity(0.08), in: RoundedRectangle(cornerRadius: 9, style: .continuous))
                .buttonStyle(.plain)
            }
        }
        .padding(16)
        .background(.regularMaterial, in: RoundedRectangle(cornerRadius: 14, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: 14, style: .continuous)
                .stroke(Color.primary.opacity(0.10), lineWidth: 0.8)
        )
    }

    private var committingCard: some View {
        HStack(spacing: 10) {
            ProgressView()
            Text(String(localized: "已定位目标，正在无损投递消息…"))
                .font(.system(size: 14, weight: .semibold))
                .foregroundStyle(.primary)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(16)
        .background(.regularMaterial, in: RoundedRectangle(cornerRadius: 14, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: 14, style: .continuous)
                .stroke(accentGreen.opacity(0.45), lineWidth: 1)
        )
    }

    private func countdownProgressBar(progress: Double) -> some View {
        GeometryReader { geo in
            ZStack(alignment: .leading) {
                Capsule()
                    .fill(Color.primary.opacity(0.10))
                Capsule()
                    .fill(accentBlue)
                    .frame(width: max(0, geo.size.width * progress))
            }
        }
        .frame(height: 4)
    }

    private func actionBadgeTitle(for cand: SmartRouteCandidateItem) -> String {
        if cand.isContinue { return String(localized: "续接老对话") }
        if cand.isStandalone { return String(localized: "新建独立会话") }
        return String(localized: "新建对话")
    }

    private func candidateCard(_ cand: SmartRouteCandidateItem, index: Int, isDisambiguate: Bool) -> some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack(spacing: 6) {
                Text(actionBadgeTitle(for: cand))
                    .font(.system(size: 11, weight: .semibold))
                    .foregroundStyle(accentBlue)
                    .padding(.horizontal, 7)
                    .padding(.vertical, 3)
                    .background(accentBlue.opacity(0.14), in: RoundedRectangle(cornerRadius: 6, style: .continuous))

                if isDisambiguate && index == 0 {
                    Text(String(localized: "默认首选 #1"))
                        .font(.system(size: 11, weight: .semibold))
                        .foregroundStyle(accentGreen)
                        .padding(.horizontal, 7)
                        .padding(.vertical, 3)
                        .background(accentGreen.opacity(0.15), in: RoundedRectangle(cornerRadius: 6, style: .continuous))
                }

                Spacer()

                let confColor = cand.isHighConfidence ? accentGreen : accentOrange
                Text("\(cand.confidencePercent)% · \(cand.isHighConfidence ? String(localized: "高置信度") : String(localized: "候选匹配"))")
                    .font(.system(size: 11, weight: .semibold).monospacedDigit())
                    .foregroundStyle(confColor)
                    .padding(.horizontal, 7)
                    .padding(.vertical, 3)
                    .background(confColor.opacity(0.15), in: RoundedRectangle(cornerRadius: 6, style: .continuous))
            }

            Text(cand.isContinue ? (cand.targetTitle ?? cand.workspaceName) : cand.workspaceName)
                .font(.system(size: 14.5, weight: .semibold))
                .foregroundStyle(.primary)
                .lineLimit(2)

            if cand.isContinue {
                Text(cand.workspaceName)
                    .font(.system(size: 12))
                    .foregroundStyle(.secondary)
            } else if let path = cand.workspacePath, !path.isEmpty {
                Text(path)
                    .font(.system(size: 11.5))
                    .foregroundStyle(.secondary)
                    .lineLimit(1)
                    .truncationMode(.middle)
            }

            if let reason = cand.reason, !reason.isEmpty {
                Text(reason)
                    .font(.system(size: 12.5))
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }

            if cand.isContinue {
                Button {
                    Task { await viewModel.commitSmartRouteContinueAsNewInWorkspace(cand) }
                } label: {
                    HStack(spacing: 4) {
                        Image(systemName: "plus.square.on.square")
                            .font(.system(size: 11.5))
                        Text(String(localized: "改为在该工作区新建对话"))
                            .font(.system(size: 11.5, weight: .medium))
                    }
                    .padding(.horizontal, 10)
                    .padding(.vertical, 6)
                    .background(Color.primary.opacity(0.08), in: RoundedRectangle(cornerRadius: 8, style: .continuous))
                }
                .buttonStyle(.plain)
                .padding(.top, 2)
            }
        }
        .padding(12)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(
            RoundedRectangle(cornerRadius: 12, style: .continuous)
                .fill(index == 0 ? accentBlue.opacity(0.07) : Color.primary.opacity(0.04))
        )
        .overlay(
            RoundedRectangle(cornerRadius: 12, style: .continuous)
                .stroke(index == 0 ? accentBlue.opacity(0.55) : Color.primary.opacity(0.10), lineWidth: 1)
        )
        .contentShape(Rectangle())
        .onTapGesture {
            Task { await viewModel.commitSmartRouteCandidate(cand) }
        }
    }

    private func workspacePickerSection(state: SmartRouteTriageState) -> some View {
        let query = state.workspaceSearchQuery.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let filtered = state.workspaces.filter { opt in
            guard !query.isEmpty else { return true }
            return opt.name.lowercased().contains(query) || (opt.path?.lowercased().contains(query) ?? false)
        }
        return VStack(alignment: .leading, spacing: 8) {
            TextField(
                String(localized: "搜索全部工作区…"),
                text: Binding(
                    get: { state.workspaceSearchQuery },
                    set: { newVal in
                        viewModel.pauseSmartRouteCountdown()
                        state.workspaceSearchQuery = newVal
                    }
                )
            )
            .textFieldStyle(.roundedBorder)
            .font(.system(size: 13))

            VStack(spacing: 4) {
                ForEach(filtered) { ws in
                    Button {
                        Task { await viewModel.commitSmartRouteWorkspaceOption(ws) }
                    } label: {
                        HStack {
                            Image(systemName: ws.isStandalone == true ? "bubble.left" : "folder")
                                .font(.system(size: 12.5))
                                .foregroundStyle(accentBlue)
                            Text(ws.name)
                                .font(.system(size: 13, weight: .medium))
                                .foregroundStyle(.primary)
                                .lineLimit(1)
                            Spacer()
                            if let p = ws.path, !p.isEmpty {
                                Text(p)
                                    .font(.system(size: 11))
                                    .foregroundStyle(.secondary)
                                    .lineLimit(1)
                                    .frame(maxWidth: 140, alignment: .trailing)
                            }
                        }
                        .padding(.horizontal, 10)
                        .padding(.vertical, 8)
                        .background(Color.primary.opacity(0.04), in: RoundedRectangle(cornerRadius: 8, style: .continuous))
                    }
                    .buttonStyle(.plain)
                }
            }
        }
    }
}
