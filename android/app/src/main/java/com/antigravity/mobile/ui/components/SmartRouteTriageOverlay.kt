package com.antigravity.mobile.ui.components

import android.provider.Settings
import androidx.compose.animation.AnimatedContent
import androidx.compose.animation.EnterTransition
import androidx.compose.animation.ExitTransition
import androidx.compose.animation.core.tween
import androidx.compose.animation.fadeIn
import androidx.compose.animation.fadeOut
import androidx.compose.animation.togetherWith
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.remember
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.SolidColor
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.StrokeJoin
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.graphics.vector.path
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import com.antigravity.mobile.data.model.SmartRouteCandidate
import com.antigravity.mobile.data.model.SmartRoutePhase
import com.antigravity.mobile.data.model.SmartRouteUiState
import com.antigravity.mobile.data.model.SmartRouteWorkspaceOption
import com.antigravity.mobile.ui.theme.LocalAppColors
import com.antigravity.mobile.ui.util.loc

val SmartSparklePlusVector: ImageVector by lazy {
    ImageVector.Builder(
        name = "SmartSparklePlus",
        defaultWidth = 24.dp,
        defaultHeight = 24.dp,
        viewportWidth = 24f,
        viewportHeight = 24f
    ).apply {
        path(
            stroke = SolidColor(Color.White),
            strokeLineWidth = 1.95f,
            strokeLineCap = StrokeCap.Round,
            strokeLineJoin = StrokeJoin.Round
        ) {
            moveTo(12f, 3f)
            lineTo(13.9f, 7.8f)
            lineTo(18.7f, 9.7f)
            lineTo(13.9f, 11.6f)
            lineTo(12f, 16.4f)
            lineTo(10.1f, 11.6f)
            lineTo(5.3f, 9.7f)
            lineTo(10.1f, 7.8f)
            close()
            moveTo(19f, 16f)
            lineTo(19f, 21f)
            moveTo(16.5f, 18.5f)
            lineTo(21.5f, 18.5f)
        }
    }.build()
}

@Composable
fun SmartRouteTriageOverlay(
    state: SmartRouteUiState,
    onManualWorkspacePick: () -> Unit,
    onCancelToEdit: () -> Unit,
    onPauseCountdown: (expandWorkspaces: Boolean) -> Unit,
    onJumpNow: () -> Unit,
    onSelectCandidate: (SmartRouteCandidate) -> Unit,
    onContinueAsNewInWorkspace: (SmartRouteCandidate) -> Unit,
    onSelectWorkspace: (SmartRouteWorkspaceOption) -> Unit,
    onSearchQueryChange: (String) -> Unit
) {
    val colors = LocalAppColors.current
    val context = LocalContext.current
    val reducedMotion = remember(context) {
        runCatching {
            Settings.Global.getFloat(context.contentResolver, Settings.Global.ANIMATOR_DURATION_SCALE, 1f) == 0f
        }.getOrDefault(false)
    }

    val scrollState = rememberScrollState()
    LaunchedEffect(scrollState.isScrollInProgress) {
        if (scrollState.isScrollInProgress && state.phase == SmartRoutePhase.DISAMBIGUATING_10S) {
            onPauseCountdown(false)
        }
    }

    Box(
        modifier = Modifier
            .fillMaxSize()
            .verticalScroll(scrollState)
            .padding(horizontal = 16.dp, vertical = 16.dp),
        contentAlignment = Alignment.TopCenter
    ) {
        AnimatedContent(
            targetState = state.phase,
            transitionSpec = {
                if (reducedMotion) {
                    EnterTransition.None togetherWith ExitTransition.None
                } else {
                    fadeIn(tween(180)) togetherWith fadeOut(tween(130))
                }
            },
            label = "SmartRoutePhaseTransition"
        ) { phase ->
            Column(
                modifier = Modifier
                    .widthIn(max = 560.dp)
                    .fillMaxWidth()
                    .clip(RoundedCornerShape(14.dp))
                    .background(colors.surface)
                    .border(0.8.dp, colors.border, RoundedCornerShape(14.dp))
                    .padding(16.dp),
                verticalArrangement = Arrangement.spacedBy(11.dp)
            ) {
                when (phase) {
                    SmartRoutePhase.IDLE -> {
                        Row(
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(10.dp)
                        ) {
                            Box(
                                modifier = Modifier
                                    .size(34.dp)
                                    .clip(RoundedCornerShape(10.dp))
                                    .background(colors.accentBlue.copy(alpha = 0.14f)),
                                contentAlignment = Alignment.Center
                            ) {
                                Icon(
                                    imageVector = SmartSparklePlusVector,
                                    contentDescription = null,
                                    tint = colors.accentBlue,
                                    modifier = Modifier.size(18.dp)
                                )
                            }
                            Text(
                                text = "智能新建对话".loc,
                                fontSize = 15.5.sp,
                                fontWeight = FontWeight.SemiBold,
                                color = colors.textPrimary
                            )
                        }
                        Text(
                            text = "无需预先选择工作区，输入需求或添加附件后点击发送，将自动匹配最佳工作区或近期对话。".loc,
                            fontSize = 13.sp,
                            lineHeight = 19.sp,
                            color = colors.textSecondary
                        )
                        SmartRouteButton(
                            label = "手动选工作区…".loc,
                            isPrimary = false,
                            onClick = onManualWorkspacePick
                        )
                    }

                    SmartRoutePhase.ANALYZING -> {
                        Row(
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(11.dp),
                            modifier = Modifier.padding(vertical = 4.dp)
                        ) {
                            CircularProgressIndicator(
                                modifier = Modifier.size(18.dp),
                                strokeWidth = 2.2.dp,
                                color = colors.accentBlue
                            )
                            Text(
                                text = "正在查找合适的工作区与对话…".loc,
                                fontSize = 14.sp,
                                fontWeight = FontWeight.Medium,
                                color = colors.textPrimary
                            )
                        }
                        Row(
                            modifier = Modifier.fillMaxWidth(),
                            horizontalArrangement = Arrangement.spacedBy(8.dp, Alignment.End)
                        ) {
                            SmartRouteButton(
                                label = "手动选工作区…".loc,
                                isPrimary = false,
                                onClick = onManualWorkspacePick
                            )
                            SmartRouteButton(
                                label = "取消 / 返回编辑".loc,
                                isPrimary = false,
                                onClick = onCancelToEdit
                            )
                        }
                    }

                    SmartRoutePhase.AUTO_COUNTDOWN_3S -> {
                        Text(
                            text = "%ss 后自动进入".loc.replace("%s", state.countdownDisplaySeconds.toString()),
                            fontSize = 12.5.sp,
                            fontWeight = FontWeight.SemiBold,
                            color = colors.accentBlue
                        )
                        SmartRouteProgressBar(progress = state.countdownProgress)
                        state.candidates.firstOrNull()?.let { top ->
                            SmartRouteCandidateCard(
                                candidate = top,
                                isTop = true,
                                showDefaultBadge = false,
                                onClick = { onSelectCandidate(top) },
                                onSwitchToNewInWs = { onContinueAsNewInWorkspace(top) }
                            )
                        }
                        Row(
                            modifier = Modifier.fillMaxWidth(),
                            horizontalArrangement = Arrangement.SpaceBetween,
                            verticalAlignment = Alignment.CenterVertically
                        ) {
                            SmartRouteButton(
                                label = "取消 / 返回编辑".loc,
                                isPrimary = false,
                                onClick = onCancelToEdit
                            )
                            Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                                SmartRouteButton(
                                    label = "改选 / 暂停".loc,
                                    isPrimary = false,
                                    onClick = { onPauseCountdown(true) }
                                )
                                SmartRouteButton(
                                    label = "立即跳转".loc,
                                    isPrimary = true,
                                    onClick = onJumpNow
                                )
                            }
                        }
                    }

                    SmartRoutePhase.DISAMBIGUATING_10S, SmartRoutePhase.PAUSED -> {
                        val isCounting = phase == SmartRoutePhase.DISAMBIGUATING_10S
                        Row(
                            modifier = Modifier.fillMaxWidth(),
                            horizontalArrangement = Arrangement.SpaceBetween,
                            verticalAlignment = Alignment.CenterVertically
                        ) {
                            Text(
                                text = if (isCounting) {
                                    "%ss 后自动选择第 1 项".loc.replace("%s", state.countdownDisplaySeconds.toString())
                                } else {
                                    "倒计时已暂停，请选择目标工作区或对话".loc
                                },
                                fontSize = 12.5.sp,
                                fontWeight = FontWeight.SemiBold,
                                color = if (isCounting) colors.accentBlue else colors.textSecondary,
                                modifier = Modifier.weight(1f)
                            )
                            if (isCounting) {
                                Spacer(modifier = Modifier.width(8.dp))
                                SmartRouteButton(
                                    label = "改选 / 暂停".loc,
                                    isPrimary = false,
                                    onClick = { onPauseCountdown(false) }
                                )
                            }
                        }
                        if (isCounting) {
                            SmartRouteProgressBar(progress = state.countdownProgress)
                        }
                        Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                            state.candidates.forEachIndexed { idx, cand ->
                                SmartRouteCandidateCard(
                                    candidate = cand,
                                    isTop = idx == 0,
                                    showDefaultBadge = idx == 0,
                                    onClick = { onSelectCandidate(cand) },
                                    onSwitchToNewInWs = { onContinueAsNewInWorkspace(cand) }
                                )
                            }
                        }
                        Row(
                            modifier = Modifier.fillMaxWidth(),
                            horizontalArrangement = Arrangement.SpaceBetween,
                            verticalAlignment = Alignment.CenterVertically
                        ) {
                            SmartRouteButton(
                                label = "其他工作区…".loc,
                                isPrimary = false,
                                onClick = { onPauseCountdown(true) }
                            )
                            SmartRouteButton(
                                label = "取消 / 返回编辑".loc,
                                isPrimary = false,
                                onClick = onCancelToEdit
                            )
                        }
                        if (state.showAllWorkspaces) {
                            SmartRouteWorkspacePicker(
                                workspaces = state.workspaces,
                                query = state.workspaceSearchQuery,
                                onQueryChange = onSearchQueryChange,
                                onSelectWorkspace = onSelectWorkspace
                            )
                        }
                    }

                    SmartRoutePhase.MANUAL_PICK -> {
                        Text(
                            text = "倒计时已暂停，请选择目标工作区或对话".loc,
                            fontSize = 13.sp,
                            fontWeight = FontWeight.SemiBold,
                            color = colors.textSecondary
                        )
                        SmartRouteWorkspacePicker(
                            workspaces = state.workspaces,
                            query = state.workspaceSearchQuery,
                            onQueryChange = onSearchQueryChange,
                            onSelectWorkspace = onSelectWorkspace
                        )
                        Row(
                            modifier = Modifier.fillMaxWidth(),
                            horizontalArrangement = Arrangement.End
                        ) {
                            SmartRouteButton(
                                label = "取消 / 返回编辑".loc,
                                isPrimary = false,
                                onClick = onCancelToEdit
                            )
                        }
                    }

                    SmartRoutePhase.COMMITTING, SmartRoutePhase.TRANSITIONING -> {
                        Row(
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(10.dp),
                            modifier = Modifier.padding(vertical = 6.dp)
                        ) {
                            CircularProgressIndicator(
                                modifier = Modifier.size(18.dp),
                                strokeWidth = 2.2.dp,
                                color = colors.accentGreen
                            )
                            Text(
                                text = "已定位目标，正在无损投递消息…".loc,
                                fontSize = 14.sp,
                                fontWeight = FontWeight.SemiBold,
                                color = colors.textPrimary
                            )
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun SmartRouteProgressBar(progress: Float) {
    val colors = LocalAppColors.current
    Box(
        modifier = Modifier
            .fillMaxWidth()
            .height(4.dp)
            .clip(RoundedCornerShape(999.dp))
            .background(colors.border)
    ) {
        Box(
            modifier = Modifier
                .fillMaxWidth(progress.coerceIn(0f, 1f))
                .height(4.dp)
                .clip(RoundedCornerShape(999.dp))
                .background(colors.accentBlue)
        )
    }
}

@Composable
private fun SmartRouteCandidateCard(
    candidate: SmartRouteCandidate,
    isTop: Boolean,
    showDefaultBadge: Boolean,
    onClick: () -> Unit,
    onSwitchToNewInWs: () -> Unit
) {
    val colors = LocalAppColors.current
    val actionLabel = when {
        candidate.isContinue -> "续接老对话".loc
        candidate.isStandalone -> "新建独立会话".loc
        else -> "新建对话".loc
    }
    val confTint = if (candidate.isHighConfidence) colors.accentGreen else colors.accentOrange
    val confText = "${candidate.confidencePercent}% · ${if (candidate.isHighConfidence) "高置信度".loc else "候选匹配".loc}"

    Column(
        modifier = Modifier
            .fillMaxWidth()
            .clip(RoundedCornerShape(12.dp))
            .background(if (isTop) colors.accentBlue.copy(alpha = 0.08f) else colors.surfaceVariant)
            .border(
                width = 1.dp,
                color = if (isTop) colors.accentBlue.copy(alpha = 0.6f) else colors.border,
                shape = RoundedCornerShape(12.dp)
            )
            .clickable(onClick = onClick)
            .padding(12.dp),
        verticalArrangement = Arrangement.spacedBy(6.dp)
    ) {
        Row(
            modifier = Modifier.fillMaxWidth(),
            horizontalArrangement = Arrangement.SpaceBetween,
            verticalAlignment = Alignment.CenterVertically
        ) {
            Row(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                SmartRouteBadge(text = actionLabel, tint = colors.accentBlue)
                if (showDefaultBadge) {
                    SmartRouteBadge(text = "默认首选 #1".loc, tint = colors.accentGreen)
                }
            }
            SmartRouteBadge(text = confText, tint = confTint)
        }

        Text(
            text = if (candidate.isContinue) (candidate.targetTitle ?: candidate.workspaceName) else candidate.workspaceName,
            fontSize = 14.5.sp,
            fontWeight = FontWeight.SemiBold,
            color = colors.textPrimary,
            maxLines = 2,
            overflow = TextOverflow.Ellipsis
        )

        val subLine = if (candidate.isContinue) candidate.workspaceName else candidate.workspacePath.orEmpty()
        if (subLine.isNotBlank()) {
            Text(
                text = subLine,
                fontSize = 12.sp,
                color = colors.textSecondary,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis
            )
        }

        if (!candidate.reason.isNullOrBlank()) {
            Text(
                text = candidate.reason,
                fontSize = 12.5.sp,
                lineHeight = 18.sp,
                color = colors.textSecondary
            )
        }

        if (candidate.isContinue) {
            SmartRouteButton(
                label = "改为在该工作区新建对话".loc,
                isPrimary = false,
                onClick = onSwitchToNewInWs
            )
        }
    }
}

@Composable
private fun SmartRouteBadge(text: String, tint: Color) {
    Box(
        modifier = Modifier
            .clip(RoundedCornerShape(6.dp))
            .background(tint.copy(alpha = 0.15f))
            .padding(horizontal = 7.dp, vertical = 2.5.dp)
    ) {
        Text(
            text = text,
            fontSize = 11.sp,
            fontWeight = FontWeight.SemiBold,
            color = tint
        )
    }
}

@Composable
private fun SmartRouteButton(
    label: String,
    isPrimary: Boolean,
    onClick: () -> Unit
) {
    val colors = LocalAppColors.current
    Box(
        modifier = Modifier
            .clip(RoundedCornerShape(9.dp))
            .background(if (isPrimary) colors.accentBlue else colors.surfaceVariant)
            .border(
                width = 0.8.dp,
                color = if (isPrimary) colors.accentBlue else colors.border,
                shape = RoundedCornerShape(9.dp)
            )
            .clickable(onClick = onClick)
            .padding(horizontal = 12.dp, vertical = 7.dp),
        contentAlignment = Alignment.Center
    ) {
        Text(
            text = label,
            fontSize = 12.5.sp,
            fontWeight = if (isPrimary) FontWeight.SemiBold else FontWeight.Medium,
            color = if (isPrimary) Color.White else colors.textPrimary
        )
    }
}

@Composable
private fun SmartRouteWorkspacePicker(
    workspaces: List<SmartRouteWorkspaceOption>,
    query: String,
    onQueryChange: (String) -> Unit,
    onSelectWorkspace: (SmartRouteWorkspaceOption) -> Unit
) {
    val colors = LocalAppColors.current
    val trimmed = query.trim().lowercase()
    val filtered = remember(workspaces, trimmed) {
        if (trimmed.isEmpty()) workspaces
        else workspaces.filter {
            it.name.lowercase().contains(trimmed) || (it.path?.lowercase()?.contains(trimmed) == true)
        }
    }
    Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
        OutlinedTextField(
            value = query,
            onValueChange = onQueryChange,
            placeholder = { Text("搜索全部工作区…".loc, fontSize = 13.sp) },
            singleLine = true,
            modifier = Modifier.fillMaxWidth()
        )
        Column(
            modifier = Modifier
                .fillMaxWidth()
                .heightIn(max = 220.dp),
            verticalArrangement = Arrangement.spacedBy(4.dp)
        ) {
            filtered.forEach { ws ->
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clip(RoundedCornerShape(8.dp))
                        .background(colors.surfaceVariant)
                        .clickable { onSelectWorkspace(ws) }
                        .padding(horizontal = 11.dp, vertical = 9.dp),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically
                ) {
                    Text(
                        text = ws.name,
                        fontSize = 13.sp,
                        fontWeight = FontWeight.Medium,
                        color = colors.textPrimary,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.weight(1f)
                    )
                    if (!ws.path.isNullOrBlank()) {
                        Spacer(modifier = Modifier.width(8.dp))
                        Text(
                            text = ws.path,
                            fontSize = 11.sp,
                            color = colors.textSecondary,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                            modifier = Modifier.widthIn(max = 140.dp)
                        )
                    }
                }
            }
        }
    }
}
