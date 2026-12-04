package dev.remoteagent.core

import dev.remoteagent.core.store.AppReleases
import dev.remoteagent.core.store.AppUpdater
import dev.remoteagent.core.store.AppVersion
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.asCoroutineDispatcher
import kotlinx.coroutines.cancel
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeout
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import java.io.File
import java.io.IOException
import java.nio.file.Files
import java.security.MessageDigest
import java.time.Instant
import java.util.concurrent.Executors
import kotlin.test.AfterTest
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertFalse
import kotlin.test.assertIs
import kotlin.test.assertNull
import kotlin.test.assertTrue
import kotlin.time.Duration.Companion.hours
import kotlin.time.Duration.Companion.seconds

/** The app updating itself from GitHub releases (AppUpdates.kt), against a stand-in for GitHub. */
class AppUpdatesTests {
    private val server = MockWebServer()
    private val apk = "the new app".toByteArray()
    private var sums = sha(apk) + "  Remote-Agent-Android.apk\nabc  rad-linux-amd64.tar.gz\n"
    private var releasesJson = ""
    private val requests = mutableListOf<String>()
    private val dispatcher = Executors.newSingleThreadExecutor().asCoroutineDispatcher()
    private val scope = CoroutineScope(SupervisorJob() + dispatcher)
    private val dir: File = Files.createTempDirectory("updates").toFile()

    init {
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                val path = request.url.encodedPath
                synchronized(requests) { requests += path }
                return when {
                    path == "/repos/buldezir/remote-agent/releases" -> MockResponse.Builder().body(releasesJson).build()
                    path.endsWith("/SHA256SUMS") -> MockResponse.Builder().body(sums).build()
                    path.endsWith("/Remote-Agent-Android.apk") -> MockResponse.Builder().body(okio.Buffer().write(apk)).build()
                    else -> MockResponse.Builder().code(404).build()
                }
            }
        }
        server.start()
    }

    @AfterTest
    fun tearDown() {
        scope.cancel()
        dispatcher.close()
        server.close()
        dir.deleteRecursively()
    }

    private fun base() = server.url("/").toString().trimEnd('/')
    private val releases get() = AppReleases("test", api = base())

    private fun sha(b: ByteArray) = MessageDigest.getInstance("SHA-256").digest(b).joinToString("") { "%02x".format(it) }

    private fun release(tag: String, prerelease: Boolean = false, draft: Boolean = false, apk: Boolean = true): String {
        val dl = "${base()}/download/$tag"
        val assets = buildList {
            if (apk) add("""{"name":"Remote-Agent-Android.apk","browser_download_url":"$dl/Remote-Agent-Android.apk","size":11}""")
            add("""{"name":"SHA256SUMS","browser_download_url":"$dl/SHA256SUMS","size":100}""")
        }
        return """{"tag_name":"$tag","html_url":"https://example.test/$tag","draft":$draft,"prerelease":$prerelease,"assets":[${assets.joinToString(",")}]}"""
    }

    private fun publish(vararg r: String) { releasesJson = "[${r.joinToString(",")}]" }

    @Test
    fun versionCodesMatchTheGradleBuild() {
        assertEquals(30002, AppVersion.code("0.3.0-beta.2"))
        assertEquals(30099, AppVersion.code("0.3.0"))
        assertEquals(1_020_399, AppVersion.code("1.2.3"))
        assertEquals(20099, AppVersion.code("0.2"))
        assertNull(AppVersion.code("dev"))
        assertTrue(AppVersion.isPrerelease("0.3.0-beta.2"))
        assertFalse(AppVersion.isPrerelease("0.3.0"))
    }

    @Test
    fun offersTheNewestStableReleaseToAStableVersion() = runBlocking {
        publish(release("v0.5.0-beta.1", prerelease = true), release("v0.4.1"), release("v0.4.0"), release("v0.6.0", draft = true))
        assertEquals("0.4.1", releases.newer("0.4.0")?.version)
        assertNull(releases.newer("0.4.1"))
        assertNull(releases.newer("0.5.0"))
    }

    @Test
    fun offersPrereleasesToAPrerelease() = runBlocking {
        publish(release("v0.5.0-beta.2", prerelease = true), release("v0.4.1"))
        assertEquals("0.5.0-beta.2", releases.newer("0.5.0-beta.1")?.version)
        publish(release("v0.5.0"), release("v0.5.0-beta.2", prerelease = true))
        assertEquals("0.5.0", releases.newer("0.5.0-beta.2")?.version)
    }

    @Test
    fun skipsReleasesWithoutTheApp() = runBlocking {
        publish(release("v0.5.0", apk = false), release("v0.4.1"))
        assertEquals("0.4.1", releases.newer("0.4.0")?.version)
    }

    @Test
    fun downloadsTheAppCheckedAgainstItsSums() = runBlocking {
        publish(release("v0.4.1"))
        val r = releases.newer("0.4.0")!!
        val file = File(dir, "app.apk")
        var last = 0f
        releases.download(r, file) { last = it }
        assertEquals(apk.toList(), file.readBytes().toList())
        assertEquals(1f, last)
    }

    @Test
    fun deletesADownloadThatDoesNotMatch() = runBlocking {
        publish(release("v0.4.1"))
        sums = "0000  Remote-Agent-Android.apk\n"
        val file = File(dir, "app.apk")
        assertFailsWith<IOException> { releases.download(releases.newer("0.4.0")!!, file) }
        assertFalse(file.exists())
        assertEquals(emptyList(), dir.listFiles()!!.toList())
    }

    @Test
    fun readsSha256sumLines() {
        assertEquals(mapOf("a.apk" to "ab12", "b" to "cd34"), AppReleases.sums("ab12  a.apk\ncd34 *b\n\n"))
    }

    @Test
    fun updaterChecksDownloadsAndInstalls() = runBlocking {
        publish(release("v0.4.1"))
        val u = withContext(dispatcher) { AppUpdater("0.4.0", releases, dir, scope) }
        withContext(dispatcher) { u.check() }
        val available = withTimeout(5.seconds) { u.state.first { it is AppUpdater.State.Available } }
        assertEquals("0.4.1", (available as AppUpdater.State.Available).release.version)
        withContext(dispatcher) { u.download() }
        val ready = withTimeout(5.seconds) { u.state.first { it is AppUpdater.State.Ready } } as AppUpdater.State.Ready
        assertEquals(apk.toList(), ready.file.readBytes().toList())
        withContext(dispatcher) { u.installing() }
        assertIs<AppUpdater.State.Installing>(u.state.value)
        withContext(dispatcher) { u.installCancelled() }
        assertIs<AppUpdater.State.Ready>(u.state.value)
        withContext(dispatcher) { u.installing(); u.installFailed("conflict") }
        val failed = assertIs<AppUpdater.State.Failed>(u.state.value)
        assertEquals("0.4.1", failed.release?.version)
    }

    @Test
    fun updaterChecksAgainOnlyWhenDue() = runBlocking {
        publish(release("v0.4.0"))
        var now = Instant.parse("2026-12-01T00:00:00Z")
        val u = withContext(dispatcher) { AppUpdater("0.4.0", releases, dir, scope, checkEvery = 12.hours, now = { now }) }
        fun checks() = synchronized(requests) { requests.count { it.endsWith("/releases") } }
        withContext(dispatcher) { u.checkIfDue() }
        withTimeout(5.seconds) { u.state.first { it is AppUpdater.State.UpToDate } }
        withContext(dispatcher) { u.checkIfDue() }
        assertIs<AppUpdater.State.UpToDate>(u.state.value)
        assertEquals(1, checks())
        now = now.plusSeconds(13 * 3600)
        withContext(dispatcher) { u.checkIfDue() }
        withTimeout(5.seconds) { u.state.first { it is AppUpdater.State.UpToDate } }
        assertEquals(2, checks())
    }

    @Test
    fun updaterReportsAFailedCheck() = runBlocking {
        releasesJson = "not json"
        val u = withContext(dispatcher) { AppUpdater("0.4.0", releases, dir, scope) }
        withContext(dispatcher) { u.check() }
        val failed = withTimeout(5.seconds) { u.state.first { it is AppUpdater.State.Failed } } as AppUpdater.State.Failed
        assertTrue(failed.message.startsWith("Couldn't check for updates"))
    }
}
