package com.zyndata.crossstream.relay.logic

/**
 * The hub Wi-Fi as the network callback last reported it: [handle] (0 = none) and how many
 * times a joined hub Wi-Fi was lost. One immutable value, so the session loop never sees a
 * new loss count with an old handle.
 */
data class HubWifiLink(val handle: Long = 0, val losses: Int = 0) {
    /** The link after the callback reported [newHandle]; a 0 with no network joined is not a loss. */
    fun reported(newHandle: Long): HubWifiLink =
        HubWifiLink(newHandle, if (newHandle == 0L && handle != 0L) losses + 1 else losses)
}

/**
 * What a hub session does about its Wi-Fi on each tick. Pure, so JVM tests cover it.
 *
 * Android does not rejoin a lost `WifiNetworkSpecifier` network (phase 07/08), so waiting for it
 * was dead time on every hub hotspot restart or Wi-Fi drop. The first tick after a loss of the
 * joined hub Wi-Fi asks for it again ([Action.REQUEST], once per loss, no timer of its own); the
 * session gives up ([Action.GIVE_UP]) only when the Wi-Fi stays gone for [lostMs] once the hub
 * session was connected, or [joinMs] + [lostMs] before that.
 */
class HubWifiWatch(private val lostMs: Long, private val joinMs: Long) {
    enum class Action { WAIT, REQUEST, GIVE_UP }

    private var seenLosses = 0
    private var lostSince: Long? = null

    /** [connected]: the hub session was up at least once. */
    fun tick(link: HubWifiLink, connected: Boolean, nowMs: Long): Action {
        if (link.handle != 0L) { // joined (a loss already rejoined since the last tick needs nothing)
            lostSince = null
            seenLosses = link.losses
            return Action.WAIT
        }
        val since = lostSince ?: nowMs.also { lostSince = it }
        if (nowMs - since >= if (connected) lostMs else joinMs + lostMs) return Action.GIVE_UP
        if (link.losses != seenLosses) {
            seenLosses = link.losses
            return Action.REQUEST
        }
        return Action.WAIT
    }
}
