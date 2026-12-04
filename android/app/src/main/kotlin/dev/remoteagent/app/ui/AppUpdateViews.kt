package dev.remoteagent.app.ui

import android.content.Intent
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.material3.Badge
import androidx.compose.material3.BadgedBox
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.text.AnnotatedString
import androidx.compose.ui.unit.dp
import androidx.core.net.toUri
import androidx.lifecycle.compose.LifecycleResumeEffect
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import dev.remoteagent.app.BuildConfig
import dev.remoteagent.app.platform.AppInstaller
import dev.remoteagent.core.store.AppUpdater.State
import dev.remoteagent.core.store.offersUpdate
import kotlinx.coroutines.launch

/** Whether an update of the app waits for the user, for a badge on the way to Settings. */
@Composable
fun appUpdateWaiting(): Boolean {
    val updater = LocalUpdater.current ?: return false
    val state by updater.state.collectAsStateWithLifecycle()
    return state.offersUpdate
}

/** `content`, with the accent's dot when an update of the app waits. */
@Composable
fun UpdateBadge(content: @Composable () -> Unit) {
    if (appUpdateWaiting()) BadgedBox(badge = { Badge(containerColor = palette.accent) }) { content() } else content()
}

/**
 * Settings' Updates: the app's version, and its own updates from GitHub
 * releases (AppUpdater), as the Mac app's Check for Updates. Android
 * builds that aren't a tag's release only show their version.
 */
@Composable
fun AppUpdatesSection() {
    val updater = LocalUpdater.current
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val state = updater?.state?.collectAsStateWithLifecycle()?.value ?: State.Idle
    // Asked again on return from Settings › Install unknown apps.
    var canInstall by remember { mutableStateOf(AppInstaller.canInstall(context)) }
    LifecycleResumeEffect(Unit) {
        canInstall = AppInstaller.canInstall(context)
        onPauseOrDispose {}
    }
    // Download and Install goes on to install once the download is in.
    var installWhenReady by rememberSaveable { mutableStateOf(false) }

    fun install() {
        val ready = updater?.state?.value as? State.Ready ?: return
        // Without leave to install, Android's page for it, then on to install on return.
        installWhenReady = !AppInstaller.canInstall(context)
        if (installWhenReady) {
            runCatching { context.startActivity(AppInstaller.allowIntent(context)) }
            return
        }
        updater.installing()
        scope.launch {
            runCatching { AppInstaller.install(context, ready.file) }
                .onFailure { updater.installFailed(it.message ?: it::class.simpleName.orEmpty()) }
        }
    }
    LaunchedEffect(state, canInstall) {
        if (state is State.Ready && installWhenReady && canInstall) install()
    }

    val footer: String? = when {
        updater == null -> "This build doesn't update itself; the releases on GitHub do."
        state is State.UpToDate -> "Remote Agent ${updater.currentVersion} is the latest version."
        state is State.Available -> "Remote Agent ${state.release.version} is available."
        state is State.Ready && !canInstall -> "Android asks you once to let Remote Agent install its updates."
        state is State.Ready -> "Remote Agent ${state.release.version} is downloaded."
        state is State.Installing -> "Android asks you to confirm, then closes the app to update it. Open it again afterwards."
        state is State.Failed -> state.message
        else -> null
    }
    FormSection("Updates", footer = footer?.let(::AnnotatedString)) {
        Row(Modifier.fillMaxWidth().padding(12.dp), verticalAlignment = Alignment.CenterVertically) {
            Text("Version", style = Type.body, color = palette.text, modifier = Modifier.weight(1f))
            Text(BuildConfig.VERSION_NAME, style = Type.body, color = palette.subtext, maxLines = 1)
        }
        if (updater == null) return@FormSection
        FormDivider()
        when (state) {
            is State.Idle, is State.UpToDate -> ActionRow("Check for Updates", tag = "check-updates") { updater.check() }
            is State.Checking -> ActionRow("Checking for Updates…", enabled = false) {}
            is State.Available -> {
                ActionRow("Download and Install ${state.release.version}", tag = "install-update") {
                    installWhenReady = true
                    updater.download()
                }
                FormDivider()
                WhatsNewRow(state.release.url)
            }
            is State.Downloading -> Column(Modifier.fillMaxWidth().padding(12.dp)) {
                Text("Downloading ${state.release.version}… ${(state.fraction * 100).toInt()}%", style = Type.body, color = palette.subtext)
                LinearProgressIndicator(
                    progress = { state.fraction }, color = palette.accent, trackColor = palette.surface0,
                    modifier = Modifier.fillMaxWidth().padding(top = 8.dp),
                )
            }
            is State.Ready -> {
                ActionRow(if (canInstall) "Install ${state.release.version}" else "Allow Installing Updates…", tag = "install-update") { install() }
                FormDivider()
                WhatsNewRow(state.release.url)
            }
            // Should the installer's question never come, such as when the app went to the background, Try Again starts over.
            is State.Installing -> {
                ActionRow("Installing ${state.release.version}…", enabled = false) {}
                FormDivider()
                ActionRow("Try Again") { updater.installCancelled() }
            }
            is State.Failed -> {
                if (state.release != null) ActionRow("Try Again", tag = "install-update") { installWhenReady = true; updater.download() }
                else ActionRow("Check for Updates", tag = "check-updates") { updater.check() }
            }
        }
    }
}

@Composable
private fun ActionRow(title: String, enabled: Boolean = true, tag: String? = null, onClick: () -> Unit) {
    Box(
        Modifier.fillMaxWidth().clickable(enabled = enabled, onClick = onClick).padding(12.dp)
            .let { if (tag != null) it.testTag(tag) else it },
    ) {
        Text(title, style = Type.body, color = if (enabled) palette.accent else palette.subtext)
    }
}

@Composable
private fun WhatsNewRow(url: String) {
    val context = LocalContext.current
    ActionRow("What's New") { runCatching { context.startActivity(Intent(Intent.ACTION_VIEW, url.toUri())) } }
}
