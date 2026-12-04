package dev.remoteagent.core.net

import dev.remoteagent.core.protocol.InstantSerializer
import dev.remoteagent.core.protocol.WireCoding
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.put
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import java.io.IOException
import java.net.URLDecoder
import java.net.URLEncoder
import java.nio.ByteBuffer
import java.time.Instant
import java.util.Base64
import java.util.concurrent.TimeUnit

/**
 * A pairing link: parsed from a `remoteagent://pair?...` link from `rad pair`
 * (or one entry of a `remoteagent://pairall?...` link, see `parseBundle`), or
 * as `device.pairingLink` gives it, a new single-use code with the link
 * `rad pair` would print for it. Mirrors apple/RAKit/Sources/RAKit/Net/Pairing.swift,
 * with web/src/protocol/pairing.ts's stricter addresses: `http(s)://host[:port]`
 * without a path.
 */
@Serializable
data class PairingLink(
    val name: String,
    val code: String,
    /** Base URLs, in preference order. */
    val urls: List<String>,
    /** The link itself; only `device.pairingLink` gives it. */
    val link: String? = null,
    /** When the code stops working; only `device.pairingLink` gives it. */
    @Serializable(with = InstantSerializer::class) val expiresAt: Instant? = null,
) {
    /** The link again, as `rad pair` writes it. */
    fun toLinkString(): String {
        fun enc(s: String) = URLEncoder.encode(s, Charsets.UTF_8).replace("+", "%20")
        val query = listOf("name" to name, "code" to code) + urls.map { "url" to it }
        return "remoteagent://pair?" + query.joinToString("&") { (k, v) -> "$k=${enc(v)}" }
    }

    companion object {
        private val address = Regex("^https?://[^/]+$")

        /** A `remoteagent://pair?…` link (not `pairall`). */
        fun parse(text: String): PairingLink? {
            val params = query(text, "pair") ?: return null
            val code = params.firstOrNull { it.first == "code" }?.second?.ifEmpty { null } ?: return null
            val urls = usable(params.filter { it.first == "url" }.map { it.second })
            if (urls.isEmpty()) return null
            val name = params.firstOrNull { it.first == "name" }?.second?.ifEmpty { null } ?: "Server"
            return PairingLink(name, code, urls)
        }

        /**
         * The servers in a `remoteagent://pairall?v=1&d=<data>` link, which
         * pairs with several servers at once: `data` is the base64url
         * encoding (padded or not) of a JSON array, `[{"n": name, "c": code,
         * "u": [base URL…]}]`. Entries without a code or a usable URL are left
         * out, a missing name is "Server"; a link of another version, or
         * without a usable entry, is null. protocol/vectors/pairing_bundle.json
         * has the cases.
         */
        fun parseBundle(text: String): List<PairingLink>? {
            val params = query(text, "pairall") ?: return null
            if (params.firstOrNull { it.first == "v" }?.second != "1") return null
            val data = params.firstOrNull { it.first == "d" }?.second ?: return null
            val bytes = runCatching { Base64.getUrlDecoder().decode(data.trimEnd('=')) }.getOrNull() ?: return null
            val json = runCatching { Charsets.UTF_8.newDecoder().decode(ByteBuffer.wrap(bytes)).toString() }.getOrNull() ?: return null
            val entries = runCatching { WireCoding.json.parseToJsonElement(json) }.getOrNull() as? JsonArray ?: return null
            val links = entries.mapNotNull { entry ->
                val e = entry as? JsonObject ?: return@mapNotNull null
                val code = e.string("c")?.ifEmpty { null } ?: return@mapNotNull null
                val urls = usable((e["u"] as? JsonArray)?.mapNotNull { (it as? JsonPrimitive)?.takeIf { p -> p.isString }?.content } ?: emptyList())
                if (urls.isEmpty()) return@mapNotNull null
                PairingLink(e.string("n")?.ifEmpty { null } ?: "Server", code, urls)
            }
            return links.ifEmpty { null }
        }

        /** The servers a pairing link of either kind pairs with: one for `pair`, any number for `pairall`. */
        fun parseAny(text: String): List<PairingLink>? = parse(text)?.let(::listOf) ?: parseBundle(text)

        /** The query of a `remoteagent://<host>?…` link, if `text` is one, as (key, value) pairs. */
        private fun query(text: String, host: String): List<Pair<String, String>>? {
            val s = text.trim()
            val prefix = "remoteagent://$host"
            if (!s.startsWith(prefix)) return null
            val rest = s.substring(prefix.length).removePrefix("/")
            if (!rest.startsWith("?")) return null
            return rest.substring(1).split('&').filter { it.isNotEmpty() }.map {
                val eq = it.indexOf('=')
                val key = if (eq < 0) it else it.substring(0, eq)
                val value = if (eq < 0) "" else it.substring(eq + 1)
                decode(key) to decode(value)
            }
        }

        /** The base URLs clients use: http(s), with a host and no path, without a trailing slash. */
        private fun usable(urls: List<String>) = urls.map { it.trimEnd('/') }.filter { address.matches(it) }

        private fun JsonObject.string(key: String) = (this[key] as? JsonPrimitive)?.takeIf { it.isString }?.content

        private fun decode(s: String) = runCatching { URLDecoder.decode(s, Charsets.UTF_8) }.getOrDefault(s)
    }
}

@Serializable
data class PairResult(
    val serverId: String,
    val name: String,
    val protocolVersion: Int,
    val version: String,
    val token: String,
    val deviceId: String,
)

object Pairing {
    @Serializable
    private data class Health(val serverId: String)

    /**
     * The server's id from `GET /v1/health`, at the first of the link's URLs
     * that answers within `timeoutSeconds`; null when none does.
     */
    suspend fun serverId(link: PairingLink, http: OkHttpClient = Http.client, timeoutSeconds: Long = 3): String? {
        val client = http.newBuilder().callTimeout(timeoutSeconds, TimeUnit.SECONDS).build()
        for (base in link.urls) {
            try {
                val bytes = client.newCall(Request.Builder().url("$base/v1/health").build()).await().bodyOrThrow()
                return WireCoding.json.decodeFromString(Health.serializer(), bytes.decodeToString()).serverId
            } catch (_: IOException) {
            } catch (_: IllegalArgumentException) { // a bad URL, or an answer that isn't rad's
            } catch (_: RpcError) {
            }
        }
        return null
    }

    /**
     * Redeems the pairing code against each URL in order. Returns the result
     * and the URL that worked.
     */
    suspend fun pair(link: PairingLink, deviceName: String, http: OkHttpClient = Http.client): Pair<PairResult, String> {
        val client = http.newBuilder().callTimeout(6, TimeUnit.SECONDS).build()
        val body = buildJsonObject {
            put("code", link.code)
            put("deviceName", deviceName)
        }.toString().toRequestBody("application/json".toMediaType())
        var lastError = RpcError("unreachable", "No server address was reachable")
        for (base in link.urls) {
            val response = try {
                client.newCall(Request.Builder().url("$base/v1/pair").post(body).build()).await()
            } catch (_: IOException) {
                lastError = RpcError("unreachable", "Could not reach ${link.urls.joinToString(" or ")}. Check that rad is running.")
                continue
            } catch (_: IllegalArgumentException) {
                continue
            }
            try {
                val bytes = response.bodyOrThrow()
                return WireCoding.json.decodeFromString(PairResult.serializer(), bytes.decodeToString()) to base
            } catch (e: RpcError) {
                // The server answered; trying other URLs won't help.
                if (e.code == "unauthorized") throw RpcError(e.code, "The pairing code is wrong or has expired. Run `rad pair` again.")
                if (e.code != "http") throw e
                lastError = e
            }
        }
        throw lastError
    }
}
