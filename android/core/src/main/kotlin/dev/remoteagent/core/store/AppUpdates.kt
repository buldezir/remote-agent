package dev.remoteagent.core.store

import dev.remoteagent.core.net.Http
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.builtins.ListSerializer
import kotlinx.serialization.json.Json
import okhttp3.OkHttpClient
import okhttp3.Request
import java.io.File
import java.io.IOException
import java.security.MessageDigest
import java.time.Instant
import java.util.concurrent.TimeUnit
import kotlin.time.Duration
import kotlin.time.Duration.Companion.hours

/**
 * The Android app's versions, as the release workflow sets them: the tag
 * without its "v", such as 0.3.0 or 0.3.0-beta.2.
 */
object AppVersion {
    private val pattern = Regex("""^(\d+)\.(\d+)(?:\.(\d+))?(?:-[A-Za-z]*\.?(\d+))?""")

    /**
     * The version's `versionCode`, which only grows: 0.3.0-beta.2 → 30002,
     * 0.3.0 → 30099. The same sum as android/app/build.gradle.kts, so that
     * what this offers is what Android takes as newer.
     */
    fun code(version: String): Int? = pattern.find(version)?.destructured?.let { (major, minor, patch, pre) ->
        major.toInt() * 1_000_000 + minor.toInt() * 10_000 + (patch.toIntOrNull() ?: 0) * 100 + (pre.toIntOrNull() ?: 99)
    }

    fun isPrerelease(version: String): Boolean = '-' in version
}

/** A release that has the Android app. */
data class AppRelease(
    val version: String,
    val code: Int,
    val prerelease: Boolean,
    /** The release's page, with its notes. */
    val url: String,
    val apkUrl: String,
    val apkSize: Long,
    val sumsUrl: String?,
)

/**
 * The app's releases on GitHub, where the release workflow publishes the APK
 * as `Remote-Agent-Android.apk` beside `SHA256SUMS`.
 */
class AppReleases(
    private val userAgent: String,
    private val api: String = "https://api.github.com",
    private val repo: String = REPO,
    client: OkHttpClient = Http.client,
) {
    // Downloads take as long as they take; a read that stalls still fails.
    private val client = client.newBuilder().readTimeout(30, TimeUnit.SECONDS).build()

    /**
     * The newest release past `current` that has the APK, or null. A stable
     * version is offered stable releases only; a prerelease, prereleases too.
     */
    suspend fun newer(current: String): AppRelease? {
        val currentCode = AppVersion.code(current) ?: return null
        val betas = AppVersion.isPrerelease(current)
        return list().filter { it.code > currentCode && (betas || !it.prerelease) }.maxByOrNull { it.code }
    }

    /** The latest releases with the APK, drafts left out. */
    suspend fun list(): List<AppRelease> {
        val body = get("$api/repos/$repo/releases?per_page=20", "application/vnd.github+json").decodeToString()
        return json.decodeFromString(ListSerializer(GitHubRelease.serializer()), body).mapNotNull { r ->
            val version = r.tag.removePrefix("v")
            val code = AppVersion.code(version)
            val apk = r.assets.firstOrNull { it.name == APK }
            if (r.draft || code == null || apk == null) return@mapNotNull null
            AppRelease(version, code, r.prerelease, r.url, apk.url, apk.size, r.assets.firstOrNull { it.name == SUMS }?.url)
        }
    }

    /**
     * Downloads the release's APK to `dest`, checked against its SHA256SUMS:
     * a file that doesn't match is deleted, never left to install.
     */
    suspend fun download(release: AppRelease, dest: File, progress: (Float) -> Unit = {}) {
        val sumsUrl = release.sumsUrl ?: throw IOException("The release has no SHA256SUMS to check the app against.")
        val want = sums(get(sumsUrl, "application/octet-stream").decodeToString())[APK]
            ?: throw IOException("SHA256SUMS has no line for $APK.")
        withContext(Dispatchers.IO) {
            dest.parentFile?.mkdirs()
            val part = File(dest.path + ".part")
            val digest = MessageDigest.getInstance("SHA-256")
            client.newCall(request(release.apkUrl, "application/octet-stream")).execute().use { resp ->
                if (!resp.isSuccessful) throw IOException("GitHub answered ${resp.code} for the app's download.")
                val total = resp.body.contentLength().takeIf { it > 0 } ?: release.apkSize
                resp.body.byteStream().use { input ->
                    part.outputStream().use { out ->
                        val buf = ByteArray(64 * 1024)
                        var read = 0L
                        var reported = -1
                        while (true) {
                            val n = input.read(buf)
                            if (n < 0) break
                            out.write(buf, 0, n)
                            digest.update(buf, 0, n)
                            read += n
                            if (total > 0) {
                                val percent = (read * 100 / total).toInt()
                                if (percent != reported) { reported = percent; progress(read.toFloat() / total) }
                            }
                        }
                    }
                }
            }
            val got = digest.digest().joinToString("") { "%02x".format(it) }
            if (!got.equals(want, ignoreCase = true)) {
                part.delete()
                throw IOException("The download doesn't match the release's SHA256SUMS.")
            }
            if (!part.renameTo(dest)) throw IOException("Couldn't save the download.")
        }
    }

    private suspend fun get(url: String, accept: String): ByteArray = withContext(Dispatchers.IO) {
        client.newCall(request(url, accept)).execute().use { resp ->
            if (!resp.isSuccessful) throw IOException("GitHub answered ${resp.code}.")
            resp.body.bytes()
        }
    }

    private fun request(url: String, accept: String) =
        Request.Builder().url(url).header("Accept", accept).header("User-Agent", userAgent).build()

    @Serializable
    private data class GitHubRelease(
        @SerialName("tag_name") val tag: String,
        @SerialName("html_url") val url: String,
        val draft: Boolean = false,
        val prerelease: Boolean = false,
        val assets: List<GitHubAsset> = emptyList(),
    )

    @Serializable
    private data class GitHubAsset(
        val name: String,
        @SerialName("browser_download_url") val url: String,
        val size: Long = 0,
    )

    companion object {
        const val REPO = "buldezir/remote-agent"
        const val APK = "Remote-Agent-Android.apk"
        const val SUMS = "SHA256SUMS"
        private val json = Json { ignoreUnknownKeys = true }

        /** `sha256sum`'s lines, `<hex>  <name>` (or ` *<name>`), by name. */
        fun sums(text: String): Map<String, String> = text.lineSequence().mapNotNull { line ->
            val parts = line.trim().split(Regex("\\s+"), limit = 2)
            if (parts.size == 2) parts[1].removePrefix("*") to parts[0] else null
        }.toMap()
    }
}

/**
 * The app updating itself: it looks for a newer release, downloads its APK
 * and hands it to the platform's installer, which the app does
 * (`installing`, `installFailed`). Its state changes on `scope`.
 */
class AppUpdater(
    val currentVersion: String,
    private val releases: AppReleases,
    /** Where downloads go; emptied as each starts, and when the app starts. */
    private val dir: File,
    private val scope: CoroutineScope,
    private val checkEvery: Duration = 12.hours,
    private val now: () -> Instant = Instant::now,
) {
    sealed interface State {
        data object Idle : State
        data object Checking : State
        data class UpToDate(val at: Instant) : State
        data class Available(val release: AppRelease) : State
        data class Downloading(val release: AppRelease, val fraction: Float) : State
        /** Downloaded and checked, for the installer. */
        data class Ready(val release: AppRelease, val file: File) : State
        /** With the installer, which asks to install it, then replaces the app. */
        data class Installing(val release: AppRelease, val file: File) : State
        data class Failed(val message: String, val release: AppRelease? = null) : State
    }

    private val _state = MutableStateFlow<State>(State.Idle)
    val state: StateFlow<State> = _state.asStateFlow()
    private var lastCheck: Instant? = null
    private var job: Job? = null

    init {
        // An APK left from before is the version this is now, or one it never installed.
        scope.launch(Dispatchers.IO) { dir.listFiles()?.forEach { it.delete() } }
    }

    /** Looks for an update at once, as Check for Updates does. */
    fun check() {
        val s = _state.value
        if (job?.isActive == true || s is State.Ready || s is State.Installing) return
        lastCheck = now()
        _state.value = State.Checking
        job = scope.launch {
            _state.value = try {
                releases.newer(currentVersion)?.let { State.Available(it) } ?: State.UpToDate(now())
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                State.Failed("Couldn't check for updates: ${e.message ?: e::class.simpleName}")
            }
        }
    }

    /** Looks for an update when the last look is old, as the app comes to the front. */
    fun checkIfDue() {
        val s = _state.value
        if (s !is State.Idle && s !is State.UpToDate && s !is State.Failed) return
        val last = lastCheck
        if (last == null || !now().isBefore(last.plusMillis(checkEvery.inWholeMilliseconds))) check()
    }

    /** Downloads the update found. */
    fun download() {
        val release = when (val s = _state.value) {
            is State.Available -> s.release
            is State.Failed -> s.release ?: return
            else -> return
        }
        if (job?.isActive == true) return
        _state.value = State.Downloading(release, 0f)
        job = scope.launch {
            val file = File(dir, "Remote-Agent-Android-${release.version}.apk")
            _state.value = try {
                withContext(Dispatchers.IO) { dir.listFiles()?.forEach { it.delete() } }
                releases.download(release, file) { f -> scope.launch { if (_state.value is State.Downloading) _state.value = State.Downloading(release, f) } }
                State.Ready(release, file)
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                State.Failed("Couldn't download ${release.version}: ${e.message ?: e::class.simpleName}", release)
            }
        }
    }

    /** The installer has the download. */
    fun installing() {
        val s = _state.value as? State.Ready ?: return
        _state.value = State.Installing(s.release, s.file)
    }

    /** The user turned the install down: it waits for another try. */
    fun installCancelled() {
        val s = _state.value as? State.Installing ?: return
        _state.value = State.Ready(s.release, s.file)
    }

    /** The installer couldn't install it, such as over an app signed with another key. */
    fun installFailed(message: String) {
        val s = _state.value
        val release = (s as? State.Installing)?.release ?: (s as? State.Ready)?.release
        _state.value = State.Failed("Couldn't install ${release?.version ?: "the update"}: $message", release)
    }
}

/** Whether a newer version waits for the user: for a badge on Settings. */
val AppUpdater.State.offersUpdate: Boolean
    get() = this is AppUpdater.State.Available || this is AppUpdater.State.Downloading || this is AppUpdater.State.Ready
