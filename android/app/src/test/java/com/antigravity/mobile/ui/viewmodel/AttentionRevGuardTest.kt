package com.antigravity.mobile.ui.viewmodel

import com.antigravity.mobile.data.model.PendingInteraction
import com.antigravity.mobile.data.model.StreamUpdatePayload
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class AttentionRevGuardTest {
    private val interaction = PendingInteraction(type = "permission")

    private fun bannerFrame(rev: Long) = StreamUpdatePayload(
        attentionRev = rev,
        hasError = true,
        canProceed = true,
        pendingInteraction = interaction
    )

    private fun resolve(payload: StreamUpdatePayload, acked: Long, inFlight: Int = 0) = resolveAttentionGuard(
        payload = payload,
        ackedRev = acked,
        dismissInFlight = inFlight,
        localErrorDismissed = true,
        localInteractionDismissed = true,
        localCanProceed = false
    )

    @Test
    fun inFlightDismissKeepsLocalDismissalAgainstPreRpcFrame() {
        val r = resolve(bannerFrame(rev = 0L), acked = 0L, inFlight = 1)
        assertTrue(r.errorDismissed)
        assertTrue(r.interactionDismissed)
        assertFalse(r.canProceed)
    }

    @Test
    fun frameOlderThanAckedRevCannotResurrectBanner() {
        val r = resolve(bannerFrame(rev = 100L), acked = 200L)
        assertEquals(200L, r.ackedRev)
        assertTrue(r.errorDismissed)
        assertTrue(r.interactionDismissed)
        assertFalse(r.canProceed)
    }

    @Test
    fun frameAtOrAboveAckedRevIsAuthoritative() {
        val same = resolve(bannerFrame(rev = 200L), acked = 200L)
        assertFalse(same.errorDismissed)
        assertFalse(same.interactionDismissed)
        assertTrue(same.canProceed)

        val newer = resolve(bannerFrame(rev = 300L), acked = 200L)
        assertEquals(300L, newer.ackedRev)
        assertFalse(newer.errorDismissed)
        assertTrue(newer.canProceed)
    }

    @Test
    fun ackedRevIsMonotonic() {
        assertEquals(500L, resolve(bannerFrame(rev = 10L), acked = 500L).ackedRev)
        assertEquals(0L, resolve(StreamUpdatePayload(), acked = 0L).ackedRev)
    }

    @Test
    fun staleFrameMayStillApplyServerDismissalsAndClearedInteraction() {
        val r = resolveAttentionGuard(
            payload = StreamUpdatePayload(attentionRev = 1L, errorDismissed = true, pendingInteraction = null),
            ackedRev = 9L,
            dismissInFlight = 0,
            localErrorDismissed = false,
            localInteractionDismissed = true,
            localCanProceed = true
        )
        assertTrue(r.errorDismissed)
        assertFalse(r.interactionDismissed)
        assertFalse(r.canProceed)
    }

    @Test
    fun legacyGatewayWithoutRevIsNeverTreatedAsStale() {
        val r = resolve(bannerFrame(rev = 0L), acked = 0L)
        assertFalse(r.errorDismissed)
        assertFalse(r.interactionDismissed)
        assertTrue(r.canProceed)
    }
}
