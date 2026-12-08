package com.antigravity.mobile.data.model

import com.antigravity.mobile.data.service.PreferencesManager
import com.antigravity.mobile.ui.util.loc
import kotlinx.serialization.Serializable

/**
 * A managed relay or public entry node for a paired gateway (built-in reserved official relay,
 * self-hosted mgy-relay reverse tunnel, or direct public entry URL).
 */
@Serializable
data class RelayNodeItem(
    val id: String,
    val name: String = "",
    val kind: String = KIND_DIRECT_URL,
    val builtin: Boolean = false,
    val fromEnv: Boolean = false,
    val enabled: Boolean = true,
    val publicUrl: String = "",
    val endpoint: String? = null,
    val hasToken: Boolean = false,
    val activeNodeId: String? = null,
    val status: String? = null,
    val lastError: String? = null,
    val isLocalOnly: Boolean = false
) {
    val isOfficial: Boolean
        get() = id == OFFICIAL_ID || kind == KIND_OFFICIAL || builtin

    val isByoRelay: Boolean
        get() = kind == KIND_BYO_RELAY

    val isDirectUrl: Boolean
        get() = kind == KIND_DIRECT_URL

    fun normalizedUrl(): String? {
        val trimmed = publicUrl.trim()
        if (trimmed.isEmpty()) return null
        return PreferencesManager.normalizeUrl(trimmed)?.trimEnd('/')
    }

    fun hostDisplay(): String {
        val norm = normalizedUrl() ?: return publicUrl
        return try {
            val uri = java.net.URI(norm)
            val host = uri.host ?: norm
            if (uri.port > 0 && uri.port != 443 && uri.port != 80) "$host:${uri.port}" else host
        } catch (_: Exception) {
            norm
        }
    }

    fun displayTitle(): String {
        if (isOfficial) return "官方中继".loc
        val trimmed = name.trim()
        return trimmed.ifEmpty { hostDisplay() }
    }

    companion object {
        const val OFFICIAL_ID = "official"
        const val KIND_OFFICIAL = "official"
        const val KIND_BYO_RELAY = "byo_relay"
        const val KIND_DIRECT_URL = "direct_url"

        fun defaultOfficialPlaceholder(publicUrl: String = "", enabled: Boolean = true): RelayNodeItem =
            RelayNodeItem(
                id = OFFICIAL_ID,
                name = "官方中继",
                kind = KIND_OFFICIAL,
                builtin = true,
                fromEnv = false,
                enabled = enabled,
                publicUrl = publicUrl,
                endpoint = null,
                hasToken = false,
                activeNodeId = null,
                status = if (enabled) (if (publicUrl.isBlank()) "connecting" else "connected") else "disabled",
                lastError = null,
                isLocalOnly = false
            )
    }
}

@Serializable
data class RelaysSnapshotResponse(
    val rev: Long = 0L,
    val nodes: List<RelayNodeItem> = emptyList(),
    val node: RelayNodeItem? = null
)

@Serializable
data class RelayNodeUpsertPayload(
    val id: String? = null,
    val name: String? = null,
    val kind: String? = null,
    val publicUrl: String? = null,
    val endpoint: String? = null,
    val token: String? = null,
    val enabled: Boolean? = null
)
