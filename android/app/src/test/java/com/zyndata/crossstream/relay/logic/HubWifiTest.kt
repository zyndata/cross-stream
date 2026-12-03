package com.zyndata.crossstream.relay.logic

import com.zyndata.crossstream.relay.logic.HubWifiWatch.Action
import org.junit.Assert.assertEquals
import org.junit.Test

class HubWifiTest {
    private data class Tick(val link: HubWifiLink, val connected: Boolean, val nowMs: Long, val want: Action)

    private fun tick(handle: Long, losses: Int, nowMs: Long, want: Action, connected: Boolean = true) =
        Tick(HubWifiLink(handle, losses), connected, nowMs, want)

    @Test
    fun watch() {
        data class Case(val name: String, val ticks: List<Tick>)
        val cases = listOf(
            Case(
                "never joined: waits for the first request, gives up after join + lost time",
                listOf(
                    tick(0, 0, 0, Action.WAIT, connected = false),
                    tick(0, 0, 59_999, Action.WAIT, connected = false),
                    tick(0, 0, 60_000, Action.GIVE_UP, connected = false),
                ),
            ),
            Case(
                "lost: asks again at the first tick, once",
                listOf(
                    tick(5, 0, 0, Action.WAIT),
                    tick(0, 1, 1_000, Action.REQUEST),
                    tick(0, 1, 2_000, Action.WAIT),
                    tick(0, 1, 3_000, Action.WAIT),
                ),
            ),
            Case(
                "asked again and back: the session goes on",
                listOf(
                    tick(5, 0, 0, Action.WAIT),
                    tick(0, 1, 1_000, Action.REQUEST),
                    tick(6, 1, 2_000, Action.WAIT),
                    tick(6, 1, 60_000, Action.WAIT),
                ),
            ),
            Case(
                "asked again, never back: gives up after the lost time",
                listOf(
                    tick(5, 0, 0, Action.WAIT),
                    tick(0, 1, 1_000, Action.REQUEST),
                    tick(0, 1, 15_999, Action.WAIT),
                    tick(0, 1, 16_000, Action.GIVE_UP),
                ),
            ),
            Case(
                "lost before the hub session connected: asks again, gives up after join + lost time",
                listOf(
                    tick(5, 0, 0, Action.WAIT, connected = false),
                    tick(0, 1, 1_000, Action.REQUEST, connected = false),
                    tick(0, 1, 60_999, Action.WAIT, connected = false),
                    tick(0, 1, 61_000, Action.GIVE_UP, connected = false),
                ),
            ),
            Case(
                "lost and rejoined between two ticks: nothing to ask",
                listOf(
                    tick(5, 0, 0, Action.WAIT),
                    tick(6, 1, 1_000, Action.WAIT),
                    tick(6, 1, 2_000, Action.WAIT),
                ),
            ),
            Case(
                "lost twice: one request per loss, the give-up time restarts after a rejoin",
                listOf(
                    tick(5, 0, 0, Action.WAIT),
                    tick(0, 1, 1_000, Action.REQUEST),
                    tick(6, 1, 2_000, Action.WAIT),
                    tick(0, 2, 3_000, Action.REQUEST),
                    tick(0, 2, 17_999, Action.WAIT),
                    tick(0, 2, 18_000, Action.GIVE_UP),
                ),
            ),
            Case(
                "lost, rejoined and lost again between two ticks: one request",
                listOf(
                    tick(5, 0, 0, Action.WAIT),
                    tick(0, 2, 1_000, Action.REQUEST),
                    tick(0, 2, 2_000, Action.WAIT),
                ),
            ),
        )
        for (c in cases) {
            val w = HubWifiWatch(lostMs = 15_000, joinMs = 45_000)
            c.ticks.forEachIndexed { i, t ->
                assertEquals("${c.name}: tick $i", t.want, w.tick(t.link, t.connected, t.nowMs))
            }
        }
    }

    @Test
    fun linkReports() {
        data class Case(val name: String, val from: HubWifiLink, val handle: Long, val want: HubWifiLink)
        val cases = listOf(
            Case("joined", HubWifiLink(), 5, HubWifiLink(5, 0)),
            Case("lost counts", HubWifiLink(5, 0), 0, HubWifiLink(0, 1)),
            Case("rejoined keeps the count", HubWifiLink(0, 1), 6, HubWifiLink(6, 1)),
            Case("0 with nothing joined is not a loss", HubWifiLink(0, 1), 0, HubWifiLink(0, 1)),
            Case("a new network without a loss in between", HubWifiLink(5, 2), 6, HubWifiLink(6, 2)),
        )
        for (c in cases) assertEquals(c.name, c.want, c.from.reported(c.handle))
    }
}
