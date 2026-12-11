package com.antigravity.mobile.ui.components

import android.widget.Toast
import com.antigravity.mobile.ui.util.loc
import com.antigravity.mobile.ui.util.rememberHaptic
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.BasicTextField
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.ContentCopy
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.RectangleShape
import androidx.compose.ui.graphics.SolidColor
import androidx.compose.ui.platform.LocalClipboardManager
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.AnnotatedString
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.TextFieldValue
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import com.antigravity.mobile.ui.theme.AntigravityTheme

data class InlineSelectionChunk(
    val id: Int,
    val text: String,
    val isCode: Boolean
)

enum class InlineSelectionGranularity(val title: String) {
    SENTENCE("按句段"),
    WORD("按词块"),
    FREE("自由拖选")
}

/** Aligned 1:1 with iOS `InlineSelectionTokenizer`: URLs / paths / inline code / shell lines stay atomic. */
object InlineSelectionTokenizer {
    private val atomicRegex = Regex("""(https?://[^\s"'<>()]+|/(?:[A-Za-z0-9._~-]+/)+[A-Za-z0-9._~-]+|`[^`\n]+`)""")
    private val commandPrefixes = listOf(
        "$ ", "docker ", "git ", "npm ", "pnpm ", "go ", "make ", "curl ",
        "python ", "python3 ", "export ", "cd ", "kubectl ", "xcodebuild "
    )
    private const val WORD_SEPARATORS = "，。！？；：、,.!?;: \t"
    private const val SENTENCE_TERMINATORS = "。！？.!?"

    fun tokenize(rawText: String, granularity: InlineSelectionGranularity): List<InlineSelectionChunk> {
        val normalized = rawText.replace("\r\n", "\n").trim()
        if (normalized.isEmpty()) return emptyList()
        val result = mutableListOf<InlineSelectionChunk>()

        fun appendChunk(piece: String, isCode: Boolean) {
            val trimmed = piece.trim()
            if (trimmed.isEmpty()) return
            result.add(InlineSelectionChunk(id = result.size, text = trimmed, isCode = isCode))
        }

        fun splitProse(prose: String) {
            val boundaries = if (granularity == InlineSelectionGranularity.WORD) WORD_SEPARATORS else SENTENCE_TERMINATORS
            val buffer = StringBuilder()
            for (ch in prose.trim()) {
                buffer.append(ch)
                if (ch in boundaries) {
                    appendChunk(buffer.toString(), isCode = false)
                    buffer.clear()
                }
            }
            appendChunk(buffer.toString(), isCode = false)
        }

        for (rawLine in normalized.split('\n')) {
            val line = rawLine.trim()
            if (line.isEmpty()) continue
            if (commandPrefixes.any { line.startsWith(it) }) {
                appendChunk(line, isCode = true)
                continue
            }
            var cursor = 0
            for (match in atomicRegex.findAll(line)) {
                if (match.range.first > cursor) splitProse(line.substring(cursor, match.range.first))
                val token = match.value
                appendChunk(
                    if (token.length >= 2 && token.startsWith("`") && token.endsWith("`")) token.substring(1, token.length - 1) else token,
                    isCode = true
                )
                cursor = match.range.last + 1
            }
            if (cursor < line.length) splitProse(line.substring(cursor))
        }
        return result
    }
}

@OptIn(ExperimentalMaterial3Api::class, ExperimentalLayoutApi::class)
@Composable
fun TextSelectionSheet(
    content: String,
    onDismiss: () -> Unit,
    title: String = "选择文本".loc,
    modifier: Modifier = Modifier
) {
    val colors = AntigravityTheme.colors
    val clipboard = LocalClipboardManager.current
    val context = LocalContext.current
    val haptic = rememberHaptic()
    val sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true)
    val bodyScale = LocalMarkdownBodyScale.current
    var copiedHintVisible by remember { mutableStateOf(false) }
    var granularity by remember { mutableStateOf(InlineSelectionGranularity.SENTENCE) }
    var selectedIds by remember { mutableStateOf(emptySet<Int>()) }
    var freeValue by remember(content) { mutableStateOf(TextFieldValue(content)) }
    val chunks = remember(content, granularity) {
        if (granularity == InlineSelectionGranularity.FREE) emptyList()
        else InlineSelectionTokenizer.tokenize(content, granularity)
    }
    val selectedChunks = chunks.filter { it.id in selectedIds }
    val isFree = granularity == InlineSelectionGranularity.FREE
    val canCopySelection = isFree || selectedChunks.isNotEmpty()

    fun copySelection() {
        val text = if (isFree) {
            val sel = freeValue.selection
            val picked = if (sel.collapsed) "" else content.substring(sel.min, sel.max).trim()
            picked.ifEmpty { content }
        } else {
            selectedChunks.joinToString("\n") { it.text }
        }
        clipboard.setText(AnnotatedString(if (text.endsWith("\n")) text else "$text\n"))
        haptic.success()
        Toast.makeText(context, "已复制选中文本".loc, Toast.LENGTH_SHORT).show()
        onDismiss()
    }

    ModalBottomSheet(
        onDismissRequest = onDismiss,
        sheetState = sheetState,
        sheetMaxWidth = Dp.Unspecified,
        containerColor = Color.Transparent,
        shape = RectangleShape,
        tonalElevation = 0.dp,
        dragHandle = null,
        contentWindowInsets = { WindowInsets(0, 0, 0, 0) },
        modifier = modifier
            .fillMaxWidth()
            .fillMaxHeight()
    ) {
        TallSheetBody(containerColor = colors.background, onDismiss = onDismiss) {
            SheetGrabHandle(colors.textMuted.copy(alpha = 0.35f))

            Box(
                modifier = Modifier
                    .fillMaxWidth()
                    .padding(horizontal = 16.dp, vertical = 6.dp)
            ) {
                Text(
                    text = title,
                    color = colors.textPrimary,
                    fontSize = 17.sp,
                    fontWeight = FontWeight.SemiBold,
                    modifier = Modifier.align(Alignment.Center)
                )

                Row(
                    modifier = Modifier
                        .align(Alignment.CenterEnd)
                        .clip(RoundedCornerShape(8.dp))
                        .clickable {
                            clipboard.setText(AnnotatedString(content))
                            haptic.longPress()
                            copiedHintVisible = true
                        }
                        .padding(horizontal = 8.dp, vertical = 6.dp),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(4.dp)
                ) {
                    Icon(
                        imageVector = Icons.Default.ContentCopy,
                        contentDescription = "全部复制".loc,
                        tint = colors.accentIndigo,
                        modifier = Modifier.size(15.dp)
                    )
                    Text(
                        text = "全部复制".loc,
                        color = colors.accentIndigo,
                        fontSize = 15.sp,
                        fontWeight = FontWeight.Medium
                    )
                }
            }

            Row(
                modifier = Modifier
                    .padding(horizontal = 16.dp, vertical = 6.dp)
                    .clip(RoundedCornerShape(9.dp))
                    .background(colors.surfaceVariant)
                    .padding(2.dp),
                horizontalArrangement = Arrangement.spacedBy(2.dp)
            ) {
                InlineSelectionGranularity.entries.forEach { mode ->
                    val active = mode == granularity
                    Text(
                        text = mode.title.loc,
                        color = if (active) colors.textPrimary else colors.textSecondary,
                        fontSize = 13.sp,
                        fontWeight = if (active) FontWeight.SemiBold else FontWeight.Medium,
                        modifier = Modifier
                            .clip(RoundedCornerShape(7.dp))
                            .background(if (active) colors.background else Color.Transparent)
                            .clickable {
                                haptic.light()
                                granularity = mode
                                selectedIds = emptySet()
                            }
                            .padding(horizontal = 12.dp, vertical = 6.dp)
                    )
                }
            }

            HorizontalDivider(color = colors.border.copy(alpha = 0.5f), thickness = 0.5.dp)

            Box(
                modifier = Modifier
                    .weight(1f)
                    .fillMaxWidth()
                    .background(colors.background)
            ) {
                if (isFree) {
                    BasicTextField(
                        value = freeValue,
                        // Read-only: accept selection changes only, never text edits.
                        onValueChange = { if (it.text == content) freeValue = it },
                        readOnly = true,
                        textStyle = TextStyle(
                            color = colors.textPrimary,
                            fontSize = (15.5f * bodyScale).sp,
                            lineHeight = (23f * bodyScale).sp
                        ),
                        cursorBrush = SolidColor(colors.accentIndigo),
                        modifier = Modifier
                            .fillMaxSize()
                            .padding(start = 16.dp, end = 16.dp, top = 14.dp, bottom = 14.dp)
                    )
                } else {
                    FlowRow(
                        horizontalArrangement = Arrangement.spacedBy(6.dp),
                        verticalArrangement = Arrangement.spacedBy(6.dp),
                        modifier = Modifier
                            .fillMaxWidth()
                            .verticalScroll(rememberScrollState())
                            .padding(horizontal = 16.dp, vertical = 14.dp)
                    ) {
                        chunks.forEach { chunk ->
                            val isSelected = chunk.id in selectedIds
                            val shape = RoundedCornerShape(9.dp)
                            Text(
                                text = chunk.text,
                                color = if (chunk.isCode) colors.accentIndigo else colors.textPrimary,
                                fontSize = ((if (chunk.isCode) 12.5f else 14f) * bodyScale).sp,
                                fontFamily = if (chunk.isCode) FontFamily.Monospace else FontFamily.Default,
                                modifier = Modifier
                                    .clip(shape)
                                    .background(if (isSelected) colors.accentIndigo.copy(alpha = 0.20f) else colors.surfaceVariant)
                                    .border(
                                        width = if (isSelected) 1.2.dp else 0.6.dp,
                                        color = if (isSelected) colors.accentIndigo else colors.border,
                                        shape = shape
                                    )
                                    .clickable {
                                        haptic.light()
                                        selectedIds = if (isSelected) selectedIds - chunk.id else selectedIds + chunk.id
                                    }
                                    .padding(horizontal = 10.dp, vertical = 7.dp)
                            )
                        }
                    }
                }
            }

            HorizontalDivider(color = colors.border.copy(alpha = 0.5f), thickness = 0.5.dp)

            Row(
                modifier = Modifier
                    .fillMaxWidth()
                    .navigationBarsPadding()
                    .padding(horizontal = 16.dp, vertical = 10.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp)
            ) {
                if (selectedChunks.isNotEmpty()) {
                    Text(
                        text = "%1\$d 项 · %2\$d 字".loc(selectedChunks.size, selectedChunks.sumOf { it.text.length }),
                        color = colors.textSecondary,
                        fontSize = 12.sp,
                        fontWeight = FontWeight.Medium,
                        maxLines = 1
                    )
                }
                Spacer(modifier = Modifier.weight(1f))
                if (!isFree) {
                    val allSelected = chunks.isNotEmpty() && selectedIds.size == chunks.size
                    Text(
                        text = if (allSelected) "清空".loc else "全选".loc,
                        color = colors.textPrimary,
                        fontSize = 13.sp,
                        fontWeight = FontWeight.SemiBold,
                        modifier = Modifier
                            .clip(CircleShape)
                            .background(colors.surfaceVariant)
                            .clickable {
                                haptic.light()
                                selectedIds = if (allSelected) emptySet() else chunks.mapTo(HashSet()) { it.id }
                            }
                            .padding(horizontal = 12.dp, vertical = 7.dp)
                    )
                }
                Text(
                    text = "复制选中".loc,
                    color = Color.White,
                    fontSize = 13.sp,
                    fontWeight = FontWeight.SemiBold,
                    modifier = Modifier
                        .clip(CircleShape)
                        .background(colors.accentIndigo.copy(alpha = if (canCopySelection) 1f else 0.4f))
                        .clickable(enabled = canCopySelection) { copySelection() }
                        .padding(horizontal = 14.dp, vertical = 7.dp)
                )
            }

            CopiedHint(
                visible = copiedHintVisible,
                onHidden = { copiedHintVisible = false }
            )
        }
    }
}
