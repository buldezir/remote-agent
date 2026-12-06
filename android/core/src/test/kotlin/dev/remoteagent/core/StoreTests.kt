package dev.remoteagent.core

import dev.remoteagent.core.net.PairingLink
import dev.remoteagent.core.net.ServerMessage
import dev.remoteagent.core.net.RpcError
import dev.remoteagent.core.net.params
import dev.remoteagent.core.protocol.Approval
import dev.remoteagent.core.protocol.ApprovalOption
import dev.remoteagent.core.protocol.Draft
import dev.remoteagent.core.protocol.Event
import dev.remoteagent.core.protocol.HarnessCaps
import dev.remoteagent.core.protocol.HarnessInfo
import dev.remoteagent.core.protocol.ImageRef
import dev.remoteagent.core.protocol.Item
import dev.remoteagent.core.protocol.ItemKind
import dev.remoteagent.core.protocol.ItemStatus
import dev.remoteagent.core.protocol.OptionKind
import dev.remoteagent.core.protocol.Session
import dev.remoteagent.core.protocol.SessionStatus
import dev.remoteagent.core.protocol.Turn
import dev.remoteagent.core.protocol.UsageLimits
import dev.remoteagent.core.protocol.UsageWindow
import dev.remoteagent.core.protocol.TurnStatus
import dev.remoteagent.core.protocol.WireCoding
import dev.remoteagent.core.protocol.Workspace
import dev.remoteagent.core.store.Drafts
import dev.remoteagent.core.store.ImageCache
import dev.remoteagent.core.store.Outgoing
import dev.remoteagent.core.store.SavedServer
import dev.remoteagent.core.store.ServerConnection
import dev.remoteagent.core.store.SessionHost
import dev.remoteagent.core.store.SessionStore
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.test.runCurrent
import kotlinx.coroutines.test.runTest
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.decodeFromJsonElement
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import java.time.Instant
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertFalse
import kotlin.test.assertNotNull
import kotlin.test.assertNull
import kotlin.test.assertTrue
import kotlin.time.Duration

/** As apple/RAKit/Tests/RAKitTests/StoreTests.swift and web/src/store/sessionStore.test.ts. */
class SessionStoreTests {
    private fun event(
        seq: Long, id: String, order: Long, text: String, kind: ItemKind = ItemKind.ASSISTANT_MESSAGE, parent: String? = null,
        images: List<ImageRef>? = null,
    ) =
        Event(
            stream = "session:s", seq = seq, type = "item.upserted",
            item = Item(
                id = id, sessionId = "s", parentItemId = parent, order = order, kind = kind, status = ItemStatus.COMPLETED, text = text,
                images = images, createdAt = Instant.parse("2026-10-09T12:00:00.123456789Z"), updatedAt = Instant.parse("2026-10-09T12:00:00Z"),
            ),
        )

    private class Host(override val scope: CoroutineScope) : SessionHost {
        var subscribed = 0
        var activated = 0
        var deactivated = 0
        val calls = mutableListOf<Pair<String, JsonElement>>()
        var fail: Exception? = null
        override val isConnected = true
        override suspend fun callRaw(method: String, params: JsonElement, timeout: Duration): JsonElement {
            calls += method to params
            fail?.let { throw it }
            return JsonObject(emptyMap())
        }
        override suspend fun deliver(method: String, params: JsonElement, timeout: Duration) = callRaw(method, params, timeout)
        override fun activate(store: SessionStore) {
            activated++
        }
        override fun deactivate(store: SessionStore) {
            deactivated++
        }
        override suspend fun subscribe(store: SessionStore) {
            subscribed++
        }
    }

    @Test fun oldServerCommandFallback() = runTest {
        val host = Host(this)
        host.fail = RpcError("method_not_found", "old server")
        val store = SessionStore("s", host)
        assertEquals(emptyList(), store.commands())
        host.fail = RpcError("conflict", "runtime replaced")
        assertFailsWith<RpcError> { store.commands() }
    }

    @Test
    fun replayThenLive() {
        val s = SessionStore("s", null)
        // Replay (non-contiguous seqs are fine before synchronized).
        s.apply(listOf(event(3, "b", 2, "second"), event(7, "a", 1, "first")))
        assertTrue(s.transcript.value.isEmpty()) // not rebuilt until synchronized
        s.synchronized(7, true)
        assertEquals(listOf("a", "b"), s.transcript.value.map { it.id })
        // Live, contiguous.
        s.apply(listOf(event(8, "b", 2, "second, edited")))
        assertEquals("second, edited", s.transcript.value.last().text)
        // A duplicate seq is ignored.
        s.apply(listOf(event(8, "b", 2, "stale")))
        assertEquals("second, edited", s.transcript.value.last().text)
    }

    @Test
    fun resetDropsStaleStateButKeepsReplay() {
        val s = SessionStore("s", null)
        s.synchronized(1, true)
        s.apply(listOf(event(2, "old", 1, "old")))
        assertEquals(listOf("old"), s.transcript.value.map { it.id })
        // Resubscribe from scratch: the server replays only what exists now.
        s.beginReplay()
        s.apply(listOf(event(9, "new", 1, "new")))
        s.synchronized(9, true)
        assertEquals(listOf("new"), s.transcript.value.map { it.id })
    }

    @Test
    fun overlappingSubscriptionsKeepTheLastReplay() {
        val s = SessionStore("s", null)
        // A view subscribes while the connection resubscribes everything.
        s.beginReplay()
        s.beginReplay()
        val replay = listOf(event(3, "b", 2, "second"), event(7, "a", 1, "first"))
        s.apply(replay)
        s.synchronized(7, true)
        assertFalse(s.live) // the second subscription hasn't synchronized yet
        s.apply(replay)
        s.synchronized(7, true)
        assertTrue(s.live)
        assertEquals(listOf("a", "b"), s.transcript.value.map { it.id })
    }

    @Test
    fun gapResubscribes() = runTest {
        val h = Host(this)
        val s = SessionStore("s", h)
        s.synchronized(1, true)
        s.apply(listOf(event(5, "x", 1, "after a gap")))
        assertNull(s.items["x"])
        assertFalse(s.live)
        runCurrent()
        assertEquals(1, h.subscribed)
    }

    @Test
    fun childrenNestUnderParent() {
        val s = SessionStore("s", null)
        s.apply(listOf(event(1, "tool", 1, "", ItemKind.NOTICE), event(2, "child", 2, "sub", parent = "tool")))
        s.synchronized(2, true)
        assertEquals(listOf("tool"), s.transcript.value.map { it.id })
        assertEquals(listOf("child"), s.children(s.transcript.value.first()).map { it.id })
    }

    @Test
    fun staysActiveWhileAnyViewShowsIt() = runTest {
        val h = Host(this)
        val s = SessionStore("s", h)
        s.activate()
        s.activate()
        s.deactivate()
        assertTrue(s.isActive)
        s.deactivate()
        assertFalse(s.isActive)
        s.deactivate()
        s.activate()
        assertTrue(s.isActive)
        assertEquals(2, h.activated)
        assertEquals(1, h.deactivated)
    }

    @Test
    fun outboxKeepsPromptUntilConfirmed() = runTest {
        val h = Host(this)
        val s = SessionStore("s", h)
        s.synchronized(0, true)
        s.send("hello")
        assertEquals(listOf(Outgoing("hello", emptyList())), s.outbox.value.values.toList())
        assertEquals("session.prompt", h.calls[0].first)
        s.apply(listOf(event(1, "u", 1, "hello", ItemKind.USER_MESSAGE)))
        assertTrue(s.outbox.value.isEmpty())
    }

    @Test
    fun outboxDropsEntryWhenSendingFails() = runTest {
        val h = Host(this).apply { fail = IllegalStateException("nope") }
        val s = SessionStore("s", h)
        assertFailsWith<IllegalStateException> { s.send("hello") }
        assertTrue(s.outbox.value.isEmpty())
    }

    @Test
    fun answersShowAsSentUntilTheTranscriptHasThem() = runTest {
        val h = Host(this)
        val s = SessionStore("s", h)
        val submit = ApprovalOption("submit", "Submit", OptionKind.ALLOW_ONCE)
        fun approval(id: String, status: ItemStatus, seq: Long) = Event(
            stream = "session:s", seq = seq, type = "item.upserted",
            item = Item(
                id = id, sessionId = "s", order = seq, kind = ItemKind.APPROVAL, status = status,
                approval = Approval(title = "Pick", options = listOf(submit)),
                createdAt = Instant.parse("2026-01-01T00:00:00Z"), updatedAt = Instant.parse("2026-01-01T00:00:00Z"),
            ),
        )
        s.synchronized(0, true)
        s.apply(listOf(approval("a", ItemStatus.PENDING, 1), approval("gone", ItemStatus.PENDING, 2)))
        val item = assertNotNull(s.items["a"])
        val option = assertNotNull(item.approval?.options?.firstOrNull())

        s.respond(item, option)
        assertEquals(mapOf("a" to "submit"), s.answering.value)
        // Still pending in the transcript: a second answer isn't sent.
        s.respond(item, option)
        assertEquals(1, h.calls.count { it.first == "approval.respond" })

        // The transcript has the answer.
        s.apply(listOf(approval("a", ItemStatus.RESOLVED, 3)))
        assertTrue(s.answering.value.isEmpty())

        // A failed answer can be given again.
        val gone = assertNotNull(s.items["gone"])
        h.fail = RpcError("conflict", "approval is no longer pending")
        assertFailsWith<RpcError> { s.respond(gone, option) }
        assertTrue(s.answering.value.isEmpty())
    }

    @Test
    fun sendNowNamesTheQueuedPrompt() = runTest {
        val h = Host(this)
        val s = SessionStore("s", h)
        s.sendNow("q")
        assertEquals("session.sendNow", h.calls[0].first)
        assertEquals(params("sessionId" to "s", "itemId" to "q"), h.calls[0].second)
    }

    @Test
    fun sendNowOnAnOlderRadSaysToUpdateIt() = runTest {
        val h = Host(this).apply { fail = RpcError("method_not_found", "unknown method session.sendNow") }
        val s = SessionStore("s", h)
        val e = assertFailsWith<RpcError> { s.sendNow("q") }
        assertEquals("method_not_found", e.code)
        assertEquals("This server's rad is too old to send a queued prompt now. Update rad on it.", e.message)
        // Other errors are the server's own.
        h.fail = RpcError("not_found", "no such session")
        assertEquals("no such session", assertFailsWith<RpcError> { s.sendNow("q") }.message)
    }

    @Test
    fun steerNamesTheQueuedPrompt() = runTest {
        val h = Host(this)
        val s = SessionStore("s", h)
        s.steer("q")
        assertEquals("session.steer", h.calls[0].first)
        assertEquals(params("sessionId" to "s", "itemId" to "q"), h.calls[0].second)
    }

    @Test
    fun steerOnAnOlderRadSaysToUpdateIt() = runTest {
        val h = Host(this).apply { fail = RpcError("method_not_found", "unknown method session.steer") }
        val s = SessionStore("s", h)
        val e = assertFailsWith<RpcError> { s.steer("q") }
        assertEquals("method_not_found", e.code)
        assertEquals("This server's rad is too old to steer a prompt into a turn. Update rad on it.", e.message)
        // Other errors are the server's own.
        h.fail = RpcError("not_found", "no such session")
        assertEquals("no such session", assertFailsWith<RpcError> { s.steer("q") }.message)
    }

    @Test
    fun promptThatSteersSaysSo() = runTest {
        val h = Host(this)
        val s = SessionStore("s", h)
        s.send("also this", steer = true)
        s.send("later")
        assertEquals(JsonPrimitive(true), h.calls[0].second.jsonObject["steer"])
        assertEquals(null, h.calls[1].second.jsonObject["steer"])
    }

    @Test
    fun steersWhileAnAgentThatCanWorks() = runTest {
        val s = SessionStore("s", Host(this))
        val steers = HarnessInfo("claude", "Claude Code", "claude", installed = true, authOk = true, caps = HarnessCaps(steer = true))
        val plain = steers.copy(id = "acp:cursor", caps = HarnessCaps())
        fun status(st: SessionStatus, seq: Long) = s.apply(listOf(Event("session:s", seq, "session.upserted", session = Session(
            id = "s", projectId = "p", harness = "claude", workspace = Workspace(Workspace.Kind.ROOT, "/tmp/p"), status = st, title = "s",
            createdAt = Instant.parse("2026-10-09T12:00:00Z"), updatedAt = Instant.parse("2026-10-09T12:00:00Z"),
        ))))
        s.synchronized(0, true)
        status(SessionStatus.IDLE, 1)
        assertFalse(s.canSteer("more", steers))
        status(SessionStatus.RUNNING, 2)
        assertTrue(s.canSteer("more", steers))
        status(SessionStatus.AWAITING_APPROVAL, 3)
        assertTrue(s.canSteer("more", steers))
        assertFalse(s.canSteer("more", plain))
        assertFalse(s.canSteer("more", null))
        // Slash commands run only as prompts of their own.
        assertFalse(s.canSteer(" /compact", steers))
    }

    @Test
    fun cancelQueuedNamesTheQueuedPrompt() = runTest {
        val h = Host(this)
        val s = SessionStore("s", h)
        s.cancelQueued("q")
        assertEquals("session.cancelQueued", h.calls[0].first)
        assertEquals(params("sessionId" to "s", "itemId" to "q"), h.calls[0].second)
    }

    @Test
    fun cancelQueuedOnAnOlderRadSaysToUpdateIt() = runTest {
        val h = Host(this).apply { fail = RpcError("method_not_found", "unknown method session.cancelQueued") }
        val s = SessionStore("s", h)
        val e = assertFailsWith<RpcError> { s.cancelQueued("q") }
        assertEquals("method_not_found", e.code)
        assertEquals("This server's rad is too old to cancel a queued prompt. Update rad on it.", e.message)
        // Other errors are the server's own.
        h.fail = RpcError("not_found", "no such session")
        assertEquals("no such session", assertFailsWith<RpcError> { s.cancelQueued("q") }.message)
    }

    private val ref = ImageRef(id = "a1b2.png", mimeType = "image/png", width = 4, height = 3, size = 100)

    /** The session, with a draft of `text` and an image, or none. */
    private fun session(draft: String?) =
        WireCoding.json.decodeFromJsonElement<Session>(FakeRad.session("s")).copy(draft = draft?.let { Draft(it, listOf(ref)) })

    @Test
    fun sentDraftShowsInTheOutboxUntilConfirmed() = runTest {
        val h = Host(this)
        val s = SessionStore("s", h)
        s.setSession(session(draft = "then the changelog"))
        s.synchronized(0, true)
        s.sendDraft()
        assertEquals("session.sendDraft", h.calls[0].first)
        val p = h.calls[0].second as JsonObject
        assertEquals(setOf("commandId", "sessionId"), p.keys)
        assertEquals("s", p.getValue("sessionId").jsonPrimitive.content)
        assertEquals(listOf(Outgoing("then the changelog", listOf(ref))), s.outbox.value.values.toList())
        // As rad: the draft goes, and its prompt comes, in one batch.
        s.apply(
            listOf(
                Event(stream = "session:s", seq = 1, type = "session.upserted", session = session(draft = null)),
                event(2, "u", 1, "then the changelog", ItemKind.USER_MESSAGE, images = listOf(ref)),
            ),
        )
        assertTrue(s.outbox.value.isEmpty())
        assertNull(s.session.value?.draft)
        assertEquals(listOf("u"), s.transcript.value.map { it.id })
    }

    @Test
    fun sendingWithoutADraftFails() = runTest {
        val h = Host(this)
        val s = SessionStore("s", h)
        s.setSession(session(draft = null))
        assertEquals("conflict", assertFailsWith<RpcError> { s.sendDraft() }.code)
        assertTrue(h.calls.isEmpty())
        assertTrue(s.outbox.value.isEmpty())
    }

    @Test
    fun draftThatIsNotSentLeavesTheOutbox() = runTest {
        val h = Host(this).apply { fail = RpcError("disconnected", "Not connected to the server") }
        val s = SessionStore("s", h)
        s.setSession(session(draft = "later"))
        assertFailsWith<RpcError> { s.sendDraft() }
        assertTrue(s.outbox.value.isEmpty())
        // Still there to send again.
        assertEquals("later", s.session.value?.draft?.text)
    }

    private fun turn(seq: Long, id: String) = Event(
        stream = "session:s", seq = seq, type = "turn.upserted",
        turn = Turn(id = id, sessionId = "s", n = 1, status = TurnStatus.COMPLETED, startedAt = Instant.parse("2026-10-09T12:00:00Z")),
    )

    private fun removed(seq: Long) = Event(stream = "session:s", seq = seq, type = "session.removed", id = "s")

    @Test
    fun deletedSessionEmptiesTheStore() = runTest {
        val h = Host(this)
        val s = SessionStore("s", h)
        s.setSession(WireCoding.json.decodeFromJsonElement<Session>(FakeRad.session("s")))
        s.apply(listOf(turn(1, "t"), event(2, "a", 1, "first")))
        s.synchronized(2, true)
        s.send("unconfirmed")
        assertFalse(s.removed.value)
        // Deleted, here or on another device: the stream's next event says so.
        s.apply(listOf(removed(3)))
        assertTrue(s.removed.value)
        assertNull(s.session.value)
        assertTrue(s.turns.value.isEmpty())
        assertTrue(s.transcript.value.isEmpty())
        assertTrue(s.items.isEmpty())
        assertTrue(s.outbox.value.isEmpty())
    }

    @Test
    fun subscribingToADeletedSessionReplaysItsRemoval() {
        val s = SessionStore("s", null)
        // Its stream holds only the removal, the next in its seq.
        s.apply(listOf(removed(12)))
        assertFalse(s.removed.value) // not applied until synchronized
        s.synchronized(12, true)
        assertTrue(s.removed.value)
        assertTrue(s.transcript.value.isEmpty())
    }

    @Test
    fun setModel() = runTest {
        val h = Host(this)
        val s = SessionStore("s", h)
        s.setModel("plain", "echo", "low")
        val call = h.calls.last()
        assertEquals("session.setModel", call.first)
        val params = call.second.jsonObject
        assertEquals("s", params["sessionId"]?.jsonPrimitive?.content)
        assertEquals("plain", params["harness"]?.jsonPrimitive?.content)
        assertEquals("echo", params["model"]?.jsonPrimitive?.content)
        assertEquals("low", params["effort"]?.jsonPrimitive?.content)
        s.setModel("fake", "", "")
        val again = h.calls.last().second.jsonObject
        assertEquals("", again["model"]?.jsonPrimitive?.content)
        assertEquals("", again["effort"]?.jsonPrimitive?.content)
    }
}

/** As PairingTests in StoreTests.swift and web/src/protocol/pairing.test.ts. */
/** Drafts stay on the device, by server and session. As DraftTests in apple/RAKit/Tests/RAKitTests/StoreTests.swift. */
class DraftTests {
    private val storage = MemoryStorage()
    private val server = SavedServer("srv", "Test", listOf("http://127.0.0.1:1"), "d", Instant.now())

    @Test
    fun outliveTheStoreAndTheApp() = runTest {
        fun connection() = ServerConnection(server, "", backgroundScope, ImageCache(null), {}, storage = storage)
        val c = connection()
        c.sessionStore("a").draft = "half a thought"
        assertEquals("", c.sessionStore("b").draft)
        // The next launch reads it back.
        assertEquals("half a thought", connection().sessionStore("a").draft)
        // Sent: forgotten.
        c.sessionStore("a").draft = ""
        assertNull(storage["drafts.srv"])
    }

    @Test
    fun forgetSessionsGoneFromTheServer() {
        val d = Drafts(storage, "srv")
        d["a"] = "kept"
        d["b"] = "gone"
        d.keep { it == "a" }
        val reread = Drafts(storage, "srv")
        assertEquals("kept", reread["a"])
        assertEquals("", reread["b"])
        d.removeAll()
        assertNull(storage["drafts.srv"])
    }
}

/** The agents' usage limits the index brings (`limits.upserted`), by harness. As RAKit's ServerConnection keeps them. */
class IndexLimitsTests {
    private val server = SavedServer("srv", "Test", listOf("http://127.0.0.1:1"), "d", Instant.now())
    private val at = Instant.parse("2026-10-09T12:00:00Z")

    private fun limits(harness: String, fiveHour: Int, limited: Boolean = false) = UsageLimits(
        harness = harness,
        windows = listOf(UsageWindow("five_hour", "5h", fiveHour, at.plusSeconds(3600), 300), UsageWindow("weekly", "week", 40)),
        limited = limited,
        updatedAt = at,
    )

    private fun upserted(seq: Long, l: UsageLimits) = Event("index", seq, "limits.upserted", limits = l)

    @Test
    fun keptByAgentLiveAndDroppedOnReset() = runTest {
        val c = ServerConnection(server, "", backgroundScope, ImageCache(null), {})
        // The replay: the last of each agent's counts.
        c.handle(ServerMessage.Events("index", listOf(upserted(1, limits("claude", 10)), upserted(2, limits("codex", 50)), upserted(3, limits("claude", 20)))))
        assertEquals(emptyMap(), c.limits.value)
        c.handle(ServerMessage.Synchronized("index", 3, reset = true))
        assertEquals(mapOf("claude" to 20, "codex" to 50), c.limits.value.mapValues { it.value.windows[0].usedPercent })

        // Live: a limit hit, and an event type this app doesn't know, which changes nothing.
        c.handle(ServerMessage.Events("index", listOf(upserted(4, limits("claude", 100, limited = true)), Event("index", 5, "limits.removed", id = "codex"))))
        assertTrue(c.limits.value.getValue("claude").limited)
        assertEquals(setOf("claude", "codex"), c.limits.value.keys)

        // Caught up without a reset: kept. After the socket closes, a reset
        // replays the index afresh, without the agent that's gone.
        c.handle(ServerMessage.Synchronized("index", 5, reset = false))
        assertEquals(setOf("claude", "codex"), c.limits.value.keys)
        c.handle(ServerMessage.Closed(null))
        c.handle(ServerMessage.Events("index", listOf(upserted(1, limits("codex", 60)))))
        c.handle(ServerMessage.Synchronized("index", 1, reset = true))
        assertEquals(mapOf("codex" to 60), c.limits.value.mapValues { it.value.windows[0].usedPercent })
    }
}

class PairingTests {
    @Test
    fun parsesLink() {
        val l = assertNotNull(PairingLink.parse("remoteagent://pair?v=1&name=studio&code=abc&url=http%3A%2F%2F100.64.1.2%3A7421&url=http%3A%2F%2F127.0.0.1%3A7421"))
        assertEquals(PairingLink("studio", "abc", listOf("http://100.64.1.2:7421", "http://127.0.0.1:7421")), l)
        assertNull(PairingLink.parse("https://example.com"))
        assertNull(PairingLink.parse("remoteagent://pair?code=abc"))
    }

    @Test
    fun decodesNameWithSpaces() {
        // As written by netinfo.PairingLink for `name = "Studio Mac + iPad"`.
        val l = PairingLink.parse("remoteagent://pair?code=abc&name=Studio%20Mac%20%2B%20iPad&url=http%3A%2F%2F127.0.0.1%3A7421&v=1")
        assertEquals("Studio Mac + iPad", l?.name)
    }

    @Test
    fun keepsOnlyServerAddresses() {
        // Trailing slashes go; paths and other schemes aren't server addresses.
        val l = PairingLink.parse("  remoteagent://pair?code=abc&url=http%3A%2F%2Fh%3A1%2F&url=http%3A%2F%2Fh%3A2%2Fx&url=ftp%3A%2F%2Fh  ")
        assertEquals(listOf("http://h:1"), l?.urls)
        assertEquals("Server", l?.name)
    }

    @Test
    fun roundTrips() {
        val l = PairingLink("Studio Mac + iPad", "abc", listOf("http://127.0.0.1:7421"))
        assertEquals(l, PairingLink.parse(l.toLinkString()))
    }
}
