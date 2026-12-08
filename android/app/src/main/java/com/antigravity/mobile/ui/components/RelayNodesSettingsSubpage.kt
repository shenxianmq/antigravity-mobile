package com.antigravity.mobile.ui.components

import android.content.ClipboardManager
import android.content.Context
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.*
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import com.antigravity.mobile.data.model.RelayNodeItem
import com.antigravity.mobile.data.model.RelayNodeUpsertPayload
import com.antigravity.mobile.data.service.ApiClient
import com.antigravity.mobile.data.service.ConnectionManager
import com.antigravity.mobile.data.service.PreferencesManager
import com.antigravity.mobile.data.service.RelayPoolResolver
import com.antigravity.mobile.ui.theme.AntigravityTheme
import com.antigravity.mobile.ui.util.loc
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import java.io.IOException

@Composable
internal fun RelayNodesSubpageContent(
    prefs: PreferencesManager,
    connectionManager: ConnectionManager,
    onReconnectEvents: (() -> Unit)?
) {
    val colors = AntigravityTheme.colors
    val scope = rememberCoroutineScope()

    val storedNodes by prefs.relayNodesFlow.collectAsState()
    val pinnedRelayId by prefs.pinnedRelayNodeIdFlow.collectAsState()
    val endpointStatuses by connectionManager.endpointStatuses.collectAsState()
    val isProbing by connectionManager.isProbing.collectAsState()
    val activeGatewayBaseUrl by prefs.gatewayBaseUrlFlow.collectAsState()

    var isLoading by remember { mutableStateOf(false) }
    var isProbingAll by remember { mutableStateOf(false) }
    var mutatingNodeIds by remember { mutableStateOf<Set<String>>(emptySet()) }
    var errorMessage by remember { mutableStateOf<String?>(null) }
    var showEditorDialog by remember { mutableStateOf(false) }
    var editingNode by remember { mutableStateOf<RelayNodeItem?>(null) }
    var pendingDisableNode by remember { mutableStateOf<RelayNodeItem?>(null) }
    var followUpPollJob by remember { mutableStateOf<Job?>(null) }

    val displayedNodes = remember(storedNodes, prefs.primaryCloudUrl, prefs.relayServerUrl) {
        if (storedNodes.isNotEmpty()) {
            storedNodes
        } else {
            val fallbackCloud = prefs.primaryCloudUrl?.takeIf { it.isNotBlank() }
                ?: prefs.relayServerUrl?.takeIf { it.isNotBlank() }
                ?: ""
            val isOfficialCloud = fallbackCloud.isNotEmpty() && RelayPoolResolver.isOfficialOrPoolHost(fallbackCloud)
            buildList {
                add(RelayNodeItem.defaultOfficialPlaceholder(publicUrl = if (isOfficialCloud) fallbackCloud else "", enabled = isOfficialCloud))
                if (fallbackCloud.isNotEmpty() && !isOfficialCloud) {
                    add(
                        RelayNodeItem(
                            id = "env-custom",
                            name = "自建中继".loc,
                            kind = RelayNodeItem.KIND_BYO_RELAY,
                            builtin = false,
                            fromEnv = true,
                            enabled = true,
                            publicUrl = fallbackCloud,
                            status = "connected"
                        )
                    )
                }
            }
        }
    }

    val officialNode = remember(displayedNodes) {
        displayedNodes.firstOrNull { it.isOfficial } ?: RelayNodeItem.defaultOfficialPlaceholder(enabled = false)
    }
    val customNodes = remember(displayedNodes) {
        displayedNodes.filter { !it.isOfficial }
    }
    val activePinnedNode = remember(displayedNodes, pinnedRelayId) {
        val pid = pinnedRelayId?.takeIf { it.isNotBlank() } ?: return@remember null
        displayedNodes.firstOrNull { it.id == pid && it.enabled && it.normalizedUrl() != null }
    }
    val activeEndpointKey = ConnectionManager.normalizedEndpointKey(activeGatewayBaseUrl ?: prefs.gatewayBaseUrl)
    val lanKey = ConnectionManager.normalizedEndpointKey(prefs.lanServerUrl)
    val isActiveOnLan = activeEndpointKey != null && lanKey != null && activeEndpointKey == lanKey
    val activeLanLatencyMs = if (isActiveOnLan && lanKey != null) {
        endpointStatuses.entries
            .firstOrNull { ConnectionManager.normalizedEndpointKey(it.key) == lanKey }
            ?.value?.takeIf { it.isReachable && it.latencyMs > 0L }?.latencyMs?.coerceAtLeast(1L)
    } else null

    fun isNodeActive(node: RelayNodeItem): Boolean {
        val aKey = activeEndpointKey ?: return false
        val nUrl = node.normalizedUrl() ?: return false
        return ConnectionManager.normalizedEndpointKey(nUrl) == aKey
    }

    fun isNodePinned(node: RelayNodeItem): Boolean {
        return !pinnedRelayId.isNullOrBlank() && pinnedRelayId == node.id && node.enabled
    }

    fun isOfflineTransportError(err: Throwable?): Boolean {
        if (err == null) return false
        if (err is IOException) return true
        if (err is ApiClient.RelayApiHttpException) {
            return err.statusCode == 502 || err.statusCode == 503 || err.statusCode == 504 || err.statusCode == 530
        }
        return false
    }

    fun scheduleFollowUpSync(nodeId: String) {
        followUpPollJob?.cancel()
        followUpPollJob = scope.launch {
            val delays = listOf(1500L, 2500L, 3500L)
            for (d in delays) {
                delay(d)
                val synced = connectionManager.syncRelayNodesFromGateway(prefs, triggerProbeIfChanged = false)
                if (synced) {
                    connectionManager.probeEndpoints(prefs, forceLanProbe = true)
                    val cur = prefs.relayNodes.firstOrNull { it.id == nodeId }
                    if (cur != null && cur.status == "connected" && cur.publicUrl.isNotBlank()) {
                        return@launch
                    }
                }
            }
        }
    }

    fun refreshAndProbeAll() {
        if (!prefs.isPaired() || prefs.isDemoMode) return
        scope.launch {
            isLoading = true
            isProbingAll = true
            try {
                prefs.migrateLegacyCustomServerUrlIfNeeded()
                connectionManager.syncRelayNodesFromGateway(prefs, triggerProbeIfChanged = false)
                val prev = prefs.gatewayBaseUrl
                connectionManager.probeEndpoints(prefs, forceLanProbe = true)
                if (ConnectionManager.normalizedEndpointKey(prev) != ConnectionManager.normalizedEndpointKey(prefs.gatewayBaseUrl)) {
                    onReconnectEvents?.invoke()
                }
            } finally {
                isLoading = false
                isProbingAll = false
            }
        }
    }

    fun setPinnedNode(id: String?) {
        prefs.pinnedRelayNodeId = id
        if (!id.isNullOrBlank()) {
            prefs.relayNodes.firstOrNull { it.id == id && it.enabled }?.normalizedUrl()?.let { norm ->
                prefs.gatewayBaseUrl = norm
            }
        }
        scope.launch {
            val prev = prefs.gatewayBaseUrl
            connectionManager.probeEndpoints(prefs, forceLanProbe = true)
            if (ConnectionManager.normalizedEndpointKey(prev) != ConnectionManager.normalizedEndpointKey(prefs.gatewayBaseUrl) || id != null) {
                onReconnectEvents?.invoke()
            }
        }
    }

    fun performToggleNode(node: RelayNodeItem, newValue: Boolean) {
        errorMessage = null
        scope.launch {
            if (node.isLocalOnly) {
                val next = prefs.relayNodes.map { if (it.id == node.id) it.copy(enabled = newValue) else it }
                prefs.relayNodes = next
                if (!newValue && prefs.pinnedRelayNodeId == node.id) {
                    prefs.pinnedRelayNodeId = null
                }
                connectionManager.probeEndpoints(prefs, forceLanProbe = true)
                onReconnectEvents?.invoke()
                return@launch
            }
            val api = ApiClient.defaultInstance
            if (api == null) {
                errorMessage = "当前未连接到电脑网关，无法同步开关状态".loc
                return@launch
            }
            mutatingNodeIds = mutatingNodeIds + node.id
            try {
                val res = api.updateRelayNode(RelayNodeUpsertPayload(id = node.id, enabled = newValue))
                res.onSuccess { snap ->
                    prefs.mergeGatewayRelayNodes(snap.nodes)
                    if (!newValue && prefs.pinnedRelayNodeId == node.id) {
                        prefs.pinnedRelayNodeId = null
                    }
                    val prev = prefs.gatewayBaseUrl
                    connectionManager.probeEndpoints(prefs, forceLanProbe = true)
                    if (ConnectionManager.normalizedEndpointKey(prev) != ConnectionManager.normalizedEndpointKey(prefs.gatewayBaseUrl)) {
                        onReconnectEvents?.invoke()
                    }
                    if (newValue && (node.isOfficial || node.isByoRelay)) {
                        scheduleFollowUpSync(node.id)
                    }
                }.onFailure { err ->
                    errorMessage = err.message ?: "更新中继节点失败".loc
                }
            } finally {
                mutatingNodeIds = mutatingNodeIds - node.id
            }
        }
    }

    fun handleToggleRequest(node: RelayNodeItem, newValue: Boolean) {
        if (!newValue) {
            val enabledOthers = displayedNodes.filter { it.id != node.id && it.enabled }
            val onCellular = !connectionManager.isDirectWifi
            if (enabledOthers.isEmpty() && onCellular && isNodeActive(node)) {
                pendingDisableNode = node
                return
            }
        }
        performToggleNode(node, newValue)
    }

    fun deleteNode(node: RelayNodeItem) {
        if (node.isOfficial) return
        errorMessage = null
        scope.launch {
            if (node.isLocalOnly) {
                prefs.relayNodes = prefs.relayNodes.filterNot { it.id == node.id }
                if (prefs.pinnedRelayNodeId == node.id) prefs.pinnedRelayNodeId = null
                connectionManager.probeEndpoints(prefs, forceLanProbe = true)
                return@launch
            }
            val api = ApiClient.defaultInstance
            if (api == null) {
                errorMessage = "当前未连接到电脑网关，无法删除节点".loc
                return@launch
            }
            mutatingNodeIds = mutatingNodeIds + node.id
            try {
                api.deleteRelayNode(node.id).onSuccess { snap ->
                    prefs.mergeGatewayRelayNodes(snap.nodes)
                    if (prefs.pinnedRelayNodeId == node.id) prefs.pinnedRelayNodeId = null
                    connectionManager.probeEndpoints(prefs, forceLanProbe = true)
                    onReconnectEvents?.invoke()
                }.onFailure { err ->
                    errorMessage = err.message ?: "删除中继节点失败".loc
                }
            } finally {
                mutatingNodeIds = mutatingNodeIds - node.id
            }
        }
    }

    fun promoteLocalNode(node: RelayNodeItem) {
        val api = ApiClient.defaultInstance ?: return
        scope.launch {
            mutatingNodeIds = mutatingNodeIds + node.id
            try {
                val res = api.addRelayNode(
                    RelayNodeUpsertPayload(
                        name = node.name,
                        kind = RelayNodeItem.KIND_DIRECT_URL,
                        publicUrl = node.publicUrl,
                        enabled = node.enabled
                    )
                )
                if (res.isSuccess) {
                    val snap = res.getOrThrow()
                    val wasPinned = prefs.pinnedRelayNodeId == node.id
                    prefs.relayNodes = prefs.relayNodes.filterNot { it.id == node.id }
                    prefs.mergeGatewayRelayNodes(snap.nodes)
                    if (wasPinned) {
                        snap.node?.id?.let { prefs.pinnedRelayNodeId = it }
                    }
                } else if ((res.exceptionOrNull() as? ApiClient.RelayApiHttpException)?.statusCode == 409) {
                    prefs.relayNodes = prefs.relayNodes.filterNot { it.id == node.id }
                    connectionManager.syncRelayNodesFromGateway(prefs, triggerProbeIfChanged = false)
                } else {
                    errorMessage = res.exceptionOrNull()?.message ?: "添加中继节点失败".loc
                }
            } finally {
                mutatingNodeIds = mutatingNodeIds - node.id
            }
        }
    }

    LaunchedEffect(Unit) {
        refreshAndProbeAll()
    }
    DisposableEffect(Unit) {
        onDispose {
            followUpPollJob?.cancel()
        }
    }

    Column(
        modifier = Modifier
            .fillMaxSize()
            .verticalScroll(rememberScrollState())
            .padding(horizontal = 16.dp, vertical = 14.dp)
            .navigationBarsPadding(),
        verticalArrangement = Arrangement.spacedBy(20.dp)
    ) {
        // Section 1: 选路模式
        SettingsSection(
            title = "选路模式".loc,
            footer = "自动模式下优先使用局域网直连，离开局域网时并发测速所有已启用的中继节点并自动选择延迟最低的节点。点击节点右侧图钉可手动锁定。".loc
        ) {
            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .clip(RoundedCornerShape(12.dp))
                    .background(colors.surface)
                    .border(0.5.dp, colors.border, RoundedCornerShape(12.dp))
            ) {
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(horizontal = 16.dp, vertical = 12.dp),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(10.dp)
                ) {
                    if (activePinnedNode != null) {
                        Icon(
                            imageVector = Icons.Default.PushPin,
                            contentDescription = null,
                            tint = colors.accentIndigo,
                            modifier = Modifier.size(18.dp)
                        )
                        Column(modifier = Modifier.weight(1f)) {
                            Text(
                                text = "已手动锁定".loc,
                                color = colors.textPrimary,
                                fontSize = 15.sp,
                                fontWeight = FontWeight.SemiBold
                            )
                            Text(
                                text = activePinnedNode.displayTitle(),
                                color = colors.textSecondary,
                                fontSize = 13.sp,
                                maxLines = 1,
                                overflow = TextOverflow.Ellipsis
                            )
                        }
                        Box(
                            modifier = Modifier
                                .clip(RoundedCornerShape(8.dp))
                                .background(colors.accentIndigo.copy(alpha = 0.12f))
                                .clickable { setPinnedNode(null) }
                                .padding(horizontal = 10.dp, vertical = 5.dp)
                        ) {
                            Text(
                                text = "恢复自动".loc,
                                color = colors.accentIndigo,
                                fontSize = 12.5.sp,
                                fontWeight = FontWeight.SemiBold
                            )
                        }
                    } else {
                        Icon(
                            imageVector = Icons.Default.Bolt,
                            contentDescription = null,
                            tint = colors.accentGreen,
                            modifier = Modifier.size(18.dp)
                        )
                        Column(modifier = Modifier.weight(1f)) {
                            Text(
                                text = "自动选择最低延迟".loc,
                                color = colors.textPrimary,
                                fontSize = 15.sp,
                                fontWeight = FontWeight.SemiBold
                            )
                            val enabledCount = displayedNodes.count { it.enabled }
                            val subText = if (isActiveOnLan) {
                                if (activeLanLatencyMs != null) {
                                    "已启用 %1\$d/%2\$d 个节点".loc(enabledCount, displayedNodes.size) + " · " + "局域网".loc + " ${activeLanLatencyMs}ms"
                                } else {
                                    "已启用 %1\$d/%2\$d 个节点".loc(enabledCount, displayedNodes.size) + " · " + "局域网".loc
                                }
                            } else {
                                "已启用 %1\$d/%2\$d 个节点".loc(enabledCount, displayedNodes.size)
                            }
                            Text(
                                text = subText,
                                color = if (isActiveOnLan) colors.accentGreen else colors.textSecondary,
                                fontSize = 12.sp
                            )
                        }
                    }
                }

                HorizontalDivider(color = colors.separator.copy(alpha = 0.4f), thickness = 0.5.dp)

                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable(enabled = !isProbingAll && !isLoading && !prefs.isDemoMode) {
                            refreshAndProbeAll()
                        }
                        .padding(horizontal = 16.dp, vertical = 12.dp),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.Center
                ) {
                    if (isProbingAll || isLoading) {
                        CircularProgressIndicator(
                            modifier = Modifier.size(16.dp),
                            strokeWidth = 2.dp,
                            color = colors.accentIndigo
                        )
                        Spacer(modifier = Modifier.width(8.dp))
                        Text(
                            text = "测速与同步中...".loc,
                            color = colors.textSecondary,
                            fontSize = 14.sp
                        )
                    } else {
                        Icon(
                            imageVector = Icons.Default.Speed,
                            contentDescription = null,
                            tint = colors.accentIndigo,
                            modifier = Modifier.size(16.dp)
                        )
                        Spacer(modifier = Modifier.width(6.dp))
                        Text(
                            text = "立即全部测速".loc,
                            color = colors.accentIndigo,
                            fontSize = 14.5.sp,
                            fontWeight = FontWeight.Medium
                        )
                    }
                }
            }
        }

        if (!errorMessage.isNullOrBlank()) {
            Row(
                modifier = Modifier
                    .fillMaxWidth()
                    .clip(RoundedCornerShape(10.dp))
                    .background(colors.accentOrange.copy(alpha = 0.12f))
                    .padding(horizontal = 12.dp, vertical = 10.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp)
            ) {
                Icon(
                    imageVector = Icons.Default.Warning,
                    contentDescription = null,
                    tint = colors.accentOrange,
                    modifier = Modifier.size(16.dp)
                )
                Text(
                    text = errorMessage.orEmpty(),
                    color = colors.textPrimary,
                    fontSize = 12.5.sp,
                    modifier = Modifier.weight(1f)
                )
                Icon(
                    imageVector = Icons.Default.Close,
                    contentDescription = null,
                    tint = colors.textSecondary,
                    modifier = Modifier
                        .size(16.dp)
                        .clickable { errorMessage = null }
                )
            }
        }

        // Section 2: 官方中继（保留项）
        SettingsSection(
            title = "官方中继（保留项）".loc,
            footer = "官方多地域中继作为内置保留节点不可删除。开启后电脑端网关会自动同时挂接官方节点池并参与最低延迟测速；关闭后零流量连接官方调度器。".loc
        ) {
            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .clip(RoundedCornerShape(12.dp))
                    .background(colors.surface)
                    .border(0.5.dp, colors.border, RoundedCornerShape(12.dp))
            ) {
                RelayNodeRowItem(
                    node = officialNode,
                    isActive = isNodeActive(officialNode),
                    isPinned = isNodePinned(officialNode),
                    isBusy = mutatingNodeIds.contains(officialNode.id),
                    isProbing = isProbingAll || isProbing,
                    endpointStatus = officialNode.normalizedUrl()?.let { u ->
                        val k = ConnectionManager.normalizedEndpointKey(u)
                        endpointStatuses.entries.firstOrNull { ConnectionManager.normalizedEndpointKey(it.key) == k }?.value
                    },
                    onToggle = { handleToggleRequest(officialNode, it) },
                    onPinToggle = { setPinnedNode(if (isNodePinned(officialNode)) null else officialNode.id) },
                    onEdit = null,
                    onPromoteLocal = null
                )
            }
        }

        // Section 3: 自定义中继节点
        SettingsSection(
            title = "自定义中继节点".loc,
            footer = "统一管理所有自建节点与自定义直连入口（反代 / FRP / DDNS / IPv6 端口 / Tailscale）。点击节点左侧可编辑或删除。".loc
        ) {
            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .clip(RoundedCornerShape(12.dp))
                    .background(colors.surface)
                    .border(0.5.dp, colors.border, RoundedCornerShape(12.dp))
            ) {
                if (customNodes.isEmpty()) {
                    Text(
                        text = "尚未添加自定义中继节点".loc,
                        color = colors.textSecondary,
                        fontSize = 14.sp,
                        modifier = Modifier.padding(horizontal = 16.dp, vertical = 14.dp)
                    )
                } else {
                    customNodes.forEachIndexed { idx, node ->
                        if (idx > 0) {
                            HorizontalDivider(color = colors.separator.copy(alpha = 0.4f), thickness = 0.5.dp)
                        }
                        RelayNodeRowItem(
                            node = node,
                            isActive = isNodeActive(node),
                            isPinned = isNodePinned(node),
                            isBusy = mutatingNodeIds.contains(node.id),
                            isProbing = isProbingAll || isProbing,
                            endpointStatus = node.normalizedUrl()?.let { u ->
                                val k = ConnectionManager.normalizedEndpointKey(u)
                                endpointStatuses.entries.firstOrNull { ConnectionManager.normalizedEndpointKey(it.key) == k }?.value
                            },
                            onToggle = { handleToggleRequest(node, it) },
                            onPinToggle = { setPinnedNode(if (isNodePinned(node)) null else node.id) },
                            onEdit = {
                                editingNode = node
                                showEditorDialog = true
                            },
                            onPromoteLocal = if (node.isLocalOnly && prefs.isPaired()) {
                                { promoteLocalNode(node) }
                            } else null
                        )
                    }
                }

                HorizontalDivider(color = colors.separator.copy(alpha = 0.4f), thickness = 0.5.dp)

                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable(enabled = !prefs.isDemoMode) {
                            editingNode = null
                            showEditorDialog = true
                        }
                        .padding(horizontal = 16.dp, vertical = 13.dp),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp)
                ) {
                    Icon(
                        imageVector = Icons.Default.AddCircle,
                        contentDescription = null,
                        tint = colors.accentIndigo,
                        modifier = Modifier.size(18.dp)
                    )
                    Text(
                        text = "添加中继节点".loc,
                        color = colors.accentIndigo,
                        fontSize = 15.sp,
                        fontWeight = FontWeight.Medium
                    )
                }
            }
        }
    }

    if (showEditorDialog) {
        RelayNodeEditorDialog(
            existingNode = editingNode,
            onDismiss = { showEditorDialog = false },
            onDelete = editingNode?.let { target ->
                {
                    deleteNode(target)
                    showEditorDialog = false
                }
            },
            onSave = { name, kind, publicUrl, endpoint, token, enabled ->
                val cleanName = name.trim()
                val cleanUrl = publicUrl.trim()
                val cleanEp = endpoint.trim()
                val cleanTok = token.trim()
                val existing = editingNode

                val normalizedDirectUrl = if (kind == RelayNodeItem.KIND_DIRECT_URL) {
                    val norm = PreferencesManager.normalizeUrl(cleanUrl)?.trimEnd('/')
                    if (norm.isNullOrBlank()) {
                        return@RelayNodeEditorDialog Result.failure(
                            IllegalArgumentException("请输入有效的公网地址（例如 https://relay.example.com:20000）".loc)
                        )
                    }
                    norm
                } else null

                val payload = RelayNodeUpsertPayload(
                    id = existing?.id,
                    name = cleanName.takeIf { it.isNotEmpty() },
                    kind = kind,
                    publicUrl = normalizedDirectUrl ?: cleanUrl.takeIf { it.isNotEmpty() },
                    endpoint = if (kind == RelayNodeItem.KIND_BYO_RELAY) cleanEp.takeIf { it.isNotEmpty() } else "",
                    token = if (kind == RelayNodeItem.KIND_BYO_RELAY) cleanTok.takeIf { it.isNotEmpty() } else "",
                    enabled = enabled
                )
                val api = ApiClient.defaultInstance
                if (api != null) {
                    val res = if (existing != null && !existing.isLocalOnly) {
                        api.updateRelayNode(payload)
                    } else {
                        api.addRelayNode(payload)
                    }
                    if (res.isSuccess) {
                        val snap = res.getOrThrow()
                        if (existing != null && existing.isLocalOnly) {
                            prefs.relayNodes = prefs.relayNodes.filterNot { it.id == existing.id }
                        }
                        prefs.mergeGatewayRelayNodes(snap.nodes)
                        connectionManager.probeEndpoints(prefs, forceLanProbe = true)
                        onReconnectEvents?.invoke()
                        if (enabled && kind == RelayNodeItem.KIND_BYO_RELAY) {
                            val tid = snap.node?.id ?: existing?.id
                            if (!tid.isNullOrBlank()) scheduleFollowUpSync(tid)
                        }
                        Result.success(Unit)
                    } else if (kind == RelayNodeItem.KIND_DIRECT_URL && isOfflineTransportError(res.exceptionOrNull()) && normalizedDirectUrl != null) {
                        val host = ConnectionManager.extractHost(normalizedDirectUrl).ifEmpty { normalizedDirectUrl }
                        val localItem = RelayNodeItem(
                            id = existing?.id ?: "local-${java.util.UUID.randomUUID().toString().take(8)}",
                            name = cleanName.ifEmpty { host },
                            kind = RelayNodeItem.KIND_DIRECT_URL,
                            enabled = enabled,
                            publicUrl = normalizedDirectUrl,
                            status = if (enabled) "ready" else "disabled",
                            isLocalOnly = true
                        )
                        val base = prefs.relayNodes.ifEmpty { displayedNodes }.toMutableList()
                        val idx = base.indexOfFirst { it.id == localItem.id }
                        if (idx >= 0) base[idx] = localItem else base.add(localItem)
                        prefs.relayNodes = base
                        connectionManager.probeEndpoints(prefs, forceLanProbe = true)
                        onReconnectEvents?.invoke()
                        Result.success(Unit)
                    } else {
                        Result.failure(res.exceptionOrNull() ?: RuntimeException("保存失败".loc))
                    }
                } else if (kind == RelayNodeItem.KIND_DIRECT_URL && normalizedDirectUrl != null) {
                    val host = ConnectionManager.extractHost(normalizedDirectUrl).ifEmpty { normalizedDirectUrl }
                    val localItem = RelayNodeItem(
                        id = existing?.id ?: "local-${java.util.UUID.randomUUID().toString().take(8)}",
                        name = cleanName.ifEmpty { host },
                        kind = RelayNodeItem.KIND_DIRECT_URL,
                        enabled = enabled,
                        publicUrl = normalizedDirectUrl,
                        status = if (enabled) "ready" else "disabled",
                        isLocalOnly = true
                    )
                    val base = prefs.relayNodes.ifEmpty { displayedNodes }.toMutableList()
                    val idx = base.indexOfFirst { it.id == localItem.id }
                    if (idx >= 0) base[idx] = localItem else base.add(localItem)
                    prefs.relayNodes = base
                    connectionManager.probeEndpoints(prefs, forceLanProbe = true)
                    onReconnectEvents?.invoke()
                    Result.success(Unit)
                } else {
                    Result.failure(IllegalStateException("配置自建 mgy-relay 隧道需要当前可连接到电脑端网关".loc))
                }
            }
        )
    }

    pendingDisableNode?.let { target ->
        AlertDialog(
            onDismissRequest = { pendingDisableNode = null },
            title = { Text("关闭当前唯一中继？".loc) },
            text = { Text("关闭当前唯一已启用的中继后，在移动网络下将暂时无法连接电脑端网关。".loc) },
            confirmButton = {
                TextButton(
                    onClick = {
                        pendingDisableNode = null
                        performToggleNode(target, false)
                    }
                ) {
                    Text("确认关闭".loc, color = colors.accentRed)
                }
            },
            dismissButton = {
                TextButton(onClick = { pendingDisableNode = null }) {
                    Text("取消".loc)
                }
            }
        )
    }
}

@Composable
private fun RelayNodeRowItem(
    node: RelayNodeItem,
    isActive: Boolean,
    isPinned: Boolean,
    isBusy: Boolean,
    isProbing: Boolean,
    endpointStatus: com.antigravity.mobile.data.service.EndpointHealthStatus?,
    onToggle: (Boolean) -> Unit,
    onPinToggle: () -> Unit,
    onEdit: (() -> Unit)?,
    onPromoteLocal: (() -> Unit)?
) {
    val colors = AntigravityTheme.colors
    val (latencyText, latencyColor) = when {
        !node.enabled -> "已禁用".loc to colors.textMuted
        node.normalizedUrl() == null -> {
            if (node.status == "error") "连接异常".loc to colors.accentRed
            else "连接中...".loc to colors.accentOrange
        }
        endpointStatus != null && endpointStatus.isReachable -> {
            val ms = endpointStatus.latencyMs.coerceAtLeast(1L)
            "${ms} ms" to if (isActive) colors.accentGreen else colors.textSecondary
        }
        endpointStatus != null -> {
            val err = endpointStatus.errorMessage?.takeIf { it.startsWith("HTTP ") } ?: "不可达".loc
            err to if (err.startsWith("HTTP ")) colors.accentRed else colors.accentOrange
        }
        isProbing -> "测速中...".loc to colors.textSecondary
        else -> "待测速".loc to colors.textSecondary
    }

    val tunnelBadge: Pair<String, Color>? = when {
        node.isLocalOnly -> "仅本机".loc to colors.accentOrange
        !node.enabled -> null
        node.status == "connected" -> {
            val reg = node.activeNodeId?.takeIf { node.isOfficial && it.isNotBlank() }
            if (reg != null) ("已连接 · ${reg.uppercase()}" to colors.accentGreen)
            else ("隧道已连".loc to colors.accentGreen)
        }
        node.status == "connecting" -> "连接中...".loc to colors.accentOrange
        node.status == "error" -> "隧道异常".loc to colors.accentRed
        node.status == "ready" -> "直连入口".loc to colors.textSecondary
        else -> null
    }

    Row(
        modifier = Modifier
            .fillMaxWidth()
            .padding(horizontal = 16.dp, vertical = 12.dp),
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(8.dp)
    ) {
        Column(
            modifier = Modifier
                .weight(1f)
                .then(if (onEdit != null) Modifier.clickable { onEdit() } else Modifier),
            verticalArrangement = Arrangement.spacedBy(3.dp)
        ) {
            Row(
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(5.dp)
            ) {
                Text(
                    text = node.displayTitle(),
                    color = if (node.enabled) colors.textPrimary else colors.textMuted,
                    fontSize = 15.sp,
                    fontWeight = FontWeight.Medium,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis
                )
                RelayBadgePill(
                    text = when {
                        node.isOfficial -> "保留".loc
                        node.isByoRelay -> "自建隧道".loc
                        else -> "直连入口".loc
                    },
                    color = if (node.isByoRelay) colors.accentIndigo else colors.textSecondary
                )
                if (isActive) {
                    RelayBadgePill(text = "当前".loc, color = colors.accentGreen)
                }
                if (isPinned) {
                    RelayBadgePill(text = "已锁定".loc, color = colors.accentIndigo)
                }
            }

            if (node.publicUrl.isNotBlank()) {
                Text(
                    text = node.hostDisplay(),
                    color = colors.textSecondary,
                    fontSize = 12.sp,
                    fontFamily = FontFamily.Monospace,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis
                )
            } else if (node.isOfficial) {
                Text(
                    text = if (node.enabled) "正在分配官方节点...".loc else "开启后自动分配多地域节点".loc,
                    color = colors.textMuted,
                    fontSize = 12.sp
                )
            }

            Row(
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp)
            ) {
                if (tunnelBadge != null) {
                    Text(
                        text = tunnelBadge.first,
                        color = tunnelBadge.second,
                        fontSize = 11.5.sp,
                        fontWeight = FontWeight.Medium
                    )
                }
                Text(
                    text = latencyText,
                    color = latencyColor,
                    fontSize = 11.5.sp,
                    fontFamily = FontFamily.Monospace,
                    fontWeight = if (isActive) FontWeight.SemiBold else FontWeight.Normal
                )
            }

            if (onPromoteLocal != null) {
                Text(
                    text = "同步到电脑网关".loc,
                    color = colors.accentIndigo,
                    fontSize = 12.sp,
                    fontWeight = FontWeight.SemiBold,
                    modifier = Modifier
                        .padding(top = 2.dp)
                        .clickable { onPromoteLocal() }
                )
            }
        }

        if (node.enabled && node.normalizedUrl() != null) {
            Box(
                modifier = Modifier
                    .size(30.dp)
                    .clip(CircleShape)
                    .background(if (isPinned) colors.accentIndigo else colors.textMuted.copy(alpha = 0.14f))
                    .clickable { onPinToggle() },
                contentAlignment = Alignment.Center
            ) {
                Icon(
                    imageVector = Icons.Default.PushPin,
                    contentDescription = if (isPinned) "取消锁定".loc else "锁定此节点".loc,
                    tint = if (isPinned) Color.White else colors.textSecondary,
                    modifier = Modifier.size(15.dp)
                )
            }
        }

        if (isBusy) {
            CircularProgressIndicator(
                modifier = Modifier.size(20.dp),
                strokeWidth = 2.dp,
                color = colors.accentIndigo
            )
        } else {
            Switch(
                checked = node.enabled,
                onCheckedChange = onToggle
            )
        }
    }
}

@Composable
private fun RelayBadgePill(text: String, color: Color) {
    Text(
        text = text,
        color = color,
        fontSize = 10.sp,
        fontWeight = FontWeight.SemiBold,
        modifier = Modifier
            .clip(RoundedCornerShape(999.dp))
            .background(color.copy(alpha = 0.12f))
            .padding(horizontal = 6.dp, vertical = 1.5.dp)
    )
}

@Composable
private fun RelayNodeEditorDialog(
    existingNode: RelayNodeItem?,
    onDismiss: () -> Unit,
    onDelete: (() -> Unit)?,
    onSave: suspend (String, String, String, String, String, Boolean) -> Result<Unit>
) {
    val colors = AntigravityTheme.colors
    val context = LocalContext.current
    val scope = rememberCoroutineScope()

    var selectedKind by remember(existingNode?.id) {
        mutableStateOf(if (existingNode?.isByoRelay == true) RelayNodeItem.KIND_BYO_RELAY else RelayNodeItem.KIND_DIRECT_URL)
    }
    var name by remember(existingNode?.id) { mutableStateOf(existingNode?.name ?: "") }
    var publicUrl by remember(existingNode?.id) { mutableStateOf(existingNode?.publicUrl ?: "") }
    var enabled by remember(existingNode?.id) { mutableStateOf(existingNode?.enabled ?: true) }
    var endpoint by remember(existingNode?.id) { mutableStateOf(existingNode?.endpoint ?: "") }
    var token by remember(existingNode?.id) { mutableStateOf("") }
    var isSaving by remember { mutableStateOf(false) }
    var errorText by remember { mutableStateOf<String?>(null) }
    var pasteHint by remember { mutableStateOf<String?>(null) }

    val isByoMode = selectedKind == RelayNodeItem.KIND_BYO_RELAY
    val validationHint = when {
        isByoMode && endpoint.isBlank() -> "请填写控制端地址（如 wss://ctl.example.com/_mgy_tunnel）".loc
        isByoMode && token.isBlank() && existingNode?.hasToken != true -> "请填写 mgy-relay 签发的接入令牌（mgyr1.xxxx）".loc
        !isByoMode && publicUrl.isBlank() -> "请填写节点公网地址（如 https://relay.example.com:20000）".loc
        else -> null
    }
    val canSubmit = !isSaving && validationHint == null

    fun pasteEnvFromClipboard() {
        val cm = context.getSystemService(Context.CLIPBOARD_SERVICE) as? ClipboardManager
        val raw = cm?.primaryClip?.getItemAt(0)?.coerceToText(context)?.toString()?.trim().orEmpty()
        if (raw.isBlank()) {
            pasteHint = "剪贴板为空".loc
            return
        }
        var matched = 0
        for (line in raw.lines()) {
            val trimmed = line.trim()
            if (trimmed.isEmpty() || trimmed.startsWith("#")) continue
            val eqIdx = trimmed.indexOf('=')
            if (eqIdx <= 0) continue
            val k = trimmed.substring(0, eqIdx).trim()
            val v = trimmed.substring(eqIdx + 1).trim().trim('"', '\'', '`')
            when (k) {
                "MGY_CUSTOM_RELAY_ENDPOINT" -> if (v.isNotEmpty()) { endpoint = v; matched++ }
                "MGY_CUSTOM_RELAY_TOKEN" -> if (v.isNotEmpty()) { token = v; matched++ }
                "MGY_CUSTOM_RELAY_PUBLIC_URL" -> if (v.isNotEmpty()) { publicUrl = v; matched++ }
            }
        }
        pasteHint = when {
            matched > 0 -> "已自动填入 %d 项配置".loc(matched)
            raw.startsWith("mgyr1.") -> {
                token = raw
                "已填入接入令牌".loc
            }
            else -> "未识别到 MGY_CUSTOM_RELAY_* 环境变量".loc
        }
    }

    AlertDialog(
        onDismissRequest = { if (!isSaving) onDismiss() },
        title = {
            Text(
                text = if (existingNode == null) "添加中继节点".loc else "编辑中继节点".loc,
                fontWeight = FontWeight.SemiBold
            )
        },
        text = {
            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .verticalScroll(rememberScrollState()),
                verticalArrangement = Arrangement.spacedBy(10.dp)
            ) {
                // Explicit 2-segment node type selector (never collides with form expansion)
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clip(RoundedCornerShape(10.dp))
                        .background(colors.textMuted.copy(alpha = 0.12f))
                        .padding(3.dp),
                    horizontalArrangement = Arrangement.spacedBy(4.dp)
                ) {
                    listOf(
                        RelayNodeItem.KIND_DIRECT_URL to "直连入口".loc,
                        RelayNodeItem.KIND_BYO_RELAY to "自建隧道".loc
                    ).forEach { (kindVal, label) ->
                        val selected = selectedKind == kindVal
                        Box(
                            modifier = Modifier
                                .weight(1f)
                                .clip(RoundedCornerShape(8.dp))
                                .background(if (selected) colors.accentIndigo else Color.Transparent)
                                .clickable { selectedKind = kindVal }
                                .padding(vertical = 7.dp),
                            contentAlignment = Alignment.Center
                        ) {
                            Text(
                                text = label,
                                color = if (selected) Color.White else colors.textSecondary,
                                fontSize = 13.sp,
                                fontWeight = if (selected) FontWeight.SemiBold else FontWeight.Medium
                            )
                        }
                    }
                }

                Text(
                    text = if (isByoMode) {
                        "独立部署的 mgy-relay 服务器：保存后电脑端网关免重启自动热建立/热停止反向隧道。".loc
                    } else {
                        "反代 / FRP HTTP / DDNS / IPv6 端口 / Tailscale 等直连入口：只需填写可访问地址即可参与最低延迟测速与锁定。".loc
                    },
                    color = colors.textSecondary,
                    fontSize = 11.5.sp
                )

                OutlinedTextField(
                    value = name,
                    onValueChange = { name = it },
                    label = { Text("节点名称".loc) },
                    placeholder = { Text("如 家中直连 / 香港 VPS".loc) },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth()
                )

                if (isByoMode) {
                    OutlinedTextField(
                        value = endpoint,
                        onValueChange = { endpoint = it },
                        label = { Text("控制端地址".loc) },
                        placeholder = { Text("wss://ctl.example.com/_mgy_tunnel") },
                        singleLine = true,
                        modifier = Modifier.fillMaxWidth()
                    )
                    OutlinedTextField(
                        value = token,
                        onValueChange = { token = it },
                        label = { Text("接入令牌 Token".loc) },
                        placeholder = {
                            Text(
                                if (existingNode?.hasToken == true) "已保存在网关（留空保持不变）".loc
                                else "mgyr1.xxxx"
                            )
                        },
                        singleLine = true,
                        visualTransformation = PasswordVisualTransformation(),
                        modifier = Modifier.fillMaxWidth()
                    )
                    OutlinedTextField(
                        value = publicUrl,
                        onValueChange = { publicUrl = it },
                        label = { Text("公网入口 URL".loc) },
                        placeholder = { Text("留空则从 Token 自动推导".loc) },
                        singleLine = true,
                        modifier = Modifier.fillMaxWidth()
                    )
                    Row(
                        modifier = Modifier
                            .fillMaxWidth()
                            .clip(RoundedCornerShape(8.dp))
                            .background(colors.accentIndigo.copy(alpha = 0.1f))
                            .clickable { pasteEnvFromClipboard() }
                            .padding(horizontal = 10.dp, vertical = 8.dp),
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(6.dp)
                    ) {
                        Icon(
                            imageVector = Icons.Default.ContentPaste,
                            contentDescription = null,
                            tint = colors.accentIndigo,
                            modifier = Modifier.size(16.dp)
                        )
                        Text(
                            text = "从剪贴板粘贴 .env 配置自动填充".loc,
                            color = colors.accentIndigo,
                            fontSize = 12.5.sp,
                            fontWeight = FontWeight.Medium
                        )
                    }
                    if (!pasteHint.isNullOrBlank()) {
                        Text(
                            text = pasteHint.orEmpty(),
                            color = colors.textSecondary,
                            fontSize = 11.5.sp
                        )
                    }
                } else {
                    OutlinedTextField(
                        value = publicUrl,
                        onValueChange = { publicUrl = it },
                        label = { Text("公网入口 URL".loc) },
                        placeholder = { Text("https://host:20000") },
                        singleLine = true,
                        modifier = Modifier.fillMaxWidth()
                    )
                }

                Row(
                    modifier = Modifier.fillMaxWidth(),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.SpaceBetween
                ) {
                    Text("启用此节点".loc, color = colors.textPrimary, fontSize = 14.sp)
                    Switch(checked = enabled, onCheckedChange = { enabled = it })
                }

                if (!errorText.isNullOrBlank()) {
                    Text(
                        text = errorText.orEmpty(),
                        color = colors.accentRed,
                        fontSize = 12.sp
                    )
                } else if (validationHint != null) {
                    Text(
                        text = validationHint,
                        color = colors.textSecondary,
                        fontSize = 11.5.sp
                    )
                }
            }
        },
        confirmButton = {
            TextButton(
                enabled = canSubmit,
                onClick = {
                    scope.launch {
                        isSaving = true
                        errorText = null
                        val res = onSave(name, selectedKind, publicUrl, endpoint, token, enabled)
                        isSaving = false
                        res.onSuccess {
                            onDismiss()
                        }.onFailure { err ->
                            errorText = err.message ?: "保存失败".loc
                        }
                    }
                }
            ) {
                Text(if (isSaving) "保存中...".loc else "保存".loc, fontWeight = FontWeight.SemiBold)
            }
        },
        dismissButton = {
            Row(horizontalArrangement = Arrangement.spacedBy(4.dp)) {
                if (onDelete != null && existingNode != null) {
                    TextButton(enabled = !isSaving, onClick = onDelete) {
                        Text("删除".loc, color = colors.accentRed)
                    }
                }
                TextButton(enabled = !isSaving, onClick = onDismiss) {
                    Text("取消".loc)
                }
            }
        }
    )
}
