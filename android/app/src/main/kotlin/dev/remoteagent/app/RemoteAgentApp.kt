package dev.remoteagent.app

import android.app.Application
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.LifecycleEventObserver
import androidx.lifecycle.ProcessLifecycleOwner
import dev.remoteagent.app.platform.AppSettings
import dev.remoteagent.app.platform.KeystoreTokenStore
import dev.remoteagent.app.platform.PrefsStorage
import dev.remoteagent.core.store.AppReleases
import dev.remoteagent.core.store.AppUpdater
import dev.remoteagent.core.store.AppVersion
import dev.remoteagent.core.store.ImageCache
import dev.remoteagent.core.store.ServerStore
import dev.remoteagent.core.store.SessionSearch
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import java.io.File

/** One ServerStore for the app, as RemoteAgentApp.swift keeps one. */
class RemoteAgentApp : Application() {
    /** The stores change state here: on the main thread, for as long as the app runs. */
    val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)
    lateinit var store: ServerStore
        private set
    lateinit var settings: AppSettings
        private set
    /**
     * Search across every server, for the sidebar and the Inbox tab: one for
     * the app, so that its query and Include archived last while it runs.
     */
    /**
     * The app updating itself from GitHub releases: only a release build with a
     * version (a tag's), as the APK it installs is that build's package and key.
     * Debug and beta builds, and 0.1, a release build made without a tag, don't.
     */
    var updater: AppUpdater? = null
        private set
    val search: SessionSearch by lazy { SessionSearch(scope) { store.servers.value.map(store::connection) } }

    override fun onCreate() {
        super.onCreate()
        if (BuildConfig.DEBUG) dev.remoteagent.core.store.Log.sink = { android.util.Log.d("RemoteAgent", it) }
        settings = AppSettings(this, scope)
        store = ServerStore(PrefsStorage(this), KeystoreTokenStore(this), ImageCache(File(cacheDir, "Images")), scope)
        val version = BuildConfig.VERSION_NAME
        if (BuildConfig.BUILD_TYPE == "release" && version != "0.1" && AppVersion.code(version) != null) {
            updater = AppUpdater(version, AppReleases("RemoteAgent-Android/$version", api = BuildConfig.UPDATE_API), File(cacheDir, "Updates"), scope)
        }
        // Sockets don't survive the background; reconnect and resync on return.
        ProcessLifecycleOwner.get().lifecycle.addObserver(LifecycleEventObserver { _, event ->
            when (event) {
                Lifecycle.Event.ON_START -> {
                    store.setActive(true)
                    updater?.checkIfDue()
                }
                Lifecycle.Event.ON_STOP -> store.setActive(false)
                else -> {}
            }
        })
    }
}
