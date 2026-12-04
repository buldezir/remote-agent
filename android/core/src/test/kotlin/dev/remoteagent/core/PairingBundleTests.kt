package dev.remoteagent.core

import dev.remoteagent.core.net.Pairing
import dev.remoteagent.core.net.PairingLink
import dev.remoteagent.core.protocol.WireCoding
import kotlinx.coroutines.test.runTest
import kotlinx.serialization.Serializable
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNull

/**
 * The links every client's pairing parser shares
 * (protocol/vectors/pairing_bundle.json), as RAKit's and the web's tests check them.
 */
class PairingBundleTests {
    @Serializable
    private data class Server(val name: String, val code: String, val urls: List<String>)

    @Serializable
    private data class Case(val link: String, val servers: List<Server>)

    @Serializable
    private data class Vectors(val encode: List<Case>, val decode: List<Case>, val invalid: List<String>)

    private val v = WireCoding.json.decodeFromString(Vectors.serializer(), vector("pairing_bundle.json"))

    private fun servers(links: List<PairingLink>?) = links?.map { Server(it.name, it.code, it.urls) }

    @Test
    fun decodesBundles() {
        // The Mac's links read back as the servers they were made from.
        for (c in v.decode + v.encode) {
            assertEquals(c.servers, servers(PairingLink.parseBundle(c.link)), c.link)
            assertEquals(c.servers, servers(PairingLink.parseAny(c.link)), c.link)
            assertNull(PairingLink.parse(c.link), c.link)
        }
    }

    @Test
    fun rejectsInvalidLinks() {
        for (link in v.invalid) {
            assertNull(PairingLink.parseBundle(link), link)
            assertNull(PairingLink.parse(link), link)
            assertNull(PairingLink.parseAny(link), link)
        }
    }

    @Test
    fun pairallIsNoPairLink() {
        // A pairall link with a pair link's parameters is still not a pair link.
        assertNull(PairingLink.parse("remoteagent://pairall?code=abc&url=http%3A%2F%2F10.0.0.2%3A7421"))
        val one = PairingLink("studio", "abc", listOf("http://10.0.0.2:7421"))
        assertEquals(listOf(one), PairingLink.parseAny(one.toLinkString()))
    }

    @Test
    fun serverIdFromHealth() = runTest {
        // The first address doesn't answer (a closed port), the next one does.
        val gone = MockWebServer().apply { start() }
        val closed = gone.base()
        gone.close()
        val server = MockWebServer().apply { start() }
        try {
            server.enqueue(MockResponse.Builder().body("""{"serverId":"srv1","name":"studio","protocolVersion":1,"version":"0.4.0"}""").build())
            assertEquals("srv1", Pairing.serverId(PairingLink("studio", "abc", listOf(closed, server.base()))))
            assertEquals("/v1/health", server.takeRequest().url.encodedPath)
            server.enqueue(MockResponse.Builder().code(404).body("nope").build())
            assertNull(Pairing.serverId(PairingLink("studio", "abc", listOf(server.base()))))
        } finally {
            server.close()
        }
    }
}
