package dev.remoteagent.app.ui

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.toggleable
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.Switch
import androidx.compose.material3.SwitchDefaults
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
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
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import dev.remoteagent.app.platform.Platform
import dev.remoteagent.core.net.Pairing
import dev.remoteagent.core.net.PairingLink
import dev.remoteagent.core.store.SavedServer
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.async
import kotlinx.coroutines.awaitAll
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.launch

/** Where one server of a `pairall` link is. */
private sealed interface BundleState {
    /** Asking its `/v1/health` for its id. */
    data object Checking : BundleState
    data object Ready : BundleState
    data object AlreadyPaired : BundleState
    data object Pairing : BundleState
    data object Paired : BundleState
    data class Failed(val message: String) : BundleState
}

/** A server of the link, with its switch. */
private class BundleRow(val link: PairingLink) {
    var on by mutableStateOf(true)
    var state by mutableStateOf<BundleState>(BundleState.Checking)
}

/**
 * Pairs with several servers from one `pairall` link: a row per server with
 * a switch, off for the ones the app has paired already (their `/v1/health`
 * gives their ids). Pair pairs every chosen server at once through
 * `ServerStore.pair`, as a single link does; failures stay listed to try
 * again. Mirrors apple/Shared/Views/PairBundleView.swift.
 */
@Composable
fun PairBundleDialog(links: List<PairingLink>, onDismiss: () -> Unit, onPaired: (SavedServer) -> Unit = {}) {
    val store = LocalStore.current
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val rows = remember(links) { links.map(::BundleRow) }
    var deviceName by rememberSaveable { mutableStateOf(Platform.deviceName(context)) }
    var pairing by remember(links) { mutableStateOf(false) }

    // The servers Pair pairs.
    val chosen = rows.filter { it.on && it.state != BundleState.Paired }
    val checking = rows.any { it.state == BundleState.Checking }
    val anyPaired = rows.any { it.state == BundleState.Paired }
    // Every server chosen has paired.
    val done = anyPaired && chosen.isEmpty()

    // Asks each server for its id, and turns off the ones paired already.
    LaunchedEffect(rows) {
        for (row in rows) {
            launch {
                val id = Pairing.serverId(row.link)
                if (row.state != BundleState.Checking) return@launch
                if (id != null && store.server(id) != null) {
                    row.state = BundleState.AlreadyPaired
                    row.on = false
                } else {
                    row.state = BundleState.Ready
                }
            }
        }
    }

    fun pair() {
        val picked = chosen
        if (picked.isEmpty() || pairing) return
        pairing = true
        val name = deviceName
        for (row in picked) row.state = BundleState.Pairing
        scope.launch {
            try {
                coroutineScope {
                    picked.map { row ->
                        async {
                            row.state = try {
                                onPaired(store.pair(row.link, name))
                                BundleState.Paired
                            } catch (e: CancellationException) {
                                throw e
                            } catch (e: Exception) {
                                BundleState.Failed(e.message ?: "Pairing failed")
                            }
                        }
                    }.awaitAll()
                }
            } finally {
                pairing = false
            }
        }
    }

    FullScreenDialog({ if (!pairing) onDismiss() }) {
        Screen(
            title = { Text("Pair servers", style = Type.headline) },
            onBack = if (done || pairing) null else onDismiss,
            backIcon = Icons.close,
            backLabel = if (anyPaired) "Close" else "Cancel",
            background = palette.mantle,
            actions = {
                when {
                    pairing -> CircularProgressIndicator(Modifier.size(24.dp).padding(end = 4.dp), color = palette.subtext, strokeWidth = 2.dp)
                    done -> TextButton(onDismiss, modifier = Modifier.testTag("pair-all-done")) {
                        Text("Done", color = palette.accent, style = Type.headline)
                    }
                    else -> {
                        val enabled = chosen.isNotEmpty() && !checking
                        TextButton(::pair, enabled = enabled, modifier = Modifier.testTag("pair-all")) {
                            Text(
                                if (chosen.size == 1) "Pair 1 Server" else "Pair ${chosen.size} Servers",
                                color = if (enabled) palette.accent else palette.overlay, style = Type.headline,
                            )
                        }
                    }
                }
            },
        ) { padding ->
            Column(Modifier.fillMaxSize().padding(padding).imePadding().verticalScroll(rememberScrollState()).formWidth().testTag("pair-bundle")) {
                FormSection("Servers", footer = inlineCode("The codes are valid for 10 minutes and work once.")) {
                    rows.forEachIndexed { i, row ->
                        if (i > 0) FormDivider()
                        BundleRowView(row, i, enabled = !pairing)
                    }
                }
                FormSection("This device") {
                    FormTextField(deviceName, { deviceName = it }, "Device name", keyboardOptions = KeyboardOptions(imeAction = ImeAction.Done))
                }
            }
        }
    }
}

@Composable
private fun BundleRowView(row: BundleRow, index: Int, enabled: Boolean) {
    val state = row.state
    val switchable = state != BundleState.Pairing && state != BundleState.Paired
    Row(
        Modifier.fillMaxWidth()
            .then(if (switchable) Modifier.toggleable(row.on, enabled = enabled, role = Role.Switch) { row.on = it } else Modifier)
            .padding(horizontal = 12.dp, vertical = 8.dp)
            .testTag("pair-server-$index"),
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        Column(Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(2.dp)) {
            Text(row.link.name, style = Type.body, color = palette.text)
            val (detail, color) = when (state) {
                BundleState.Checking -> "Checking…" to palette.subtext
                BundleState.AlreadyPaired -> "Already paired" to palette.subtext
                BundleState.Paired -> "Paired" to palette.green
                is BundleState.Failed -> state.message to palette.red
                BundleState.Ready, BundleState.Pairing -> row.link.urls.first().substringAfter("://") to palette.subtext
            }
            Text(
                inlineCode(detail), style = Type.footnote, color = color,
                maxLines = if (state is BundleState.Failed) 4 else 1, overflow = TextOverflow.Ellipsis,
                modifier = Modifier.testTag("pair-server-status-$index"),
            )
        }
        when (state) {
            BundleState.Pairing -> CircularProgressIndicator(Modifier.size(22.dp), color = palette.subtext, strokeWidth = 2.dp)
            BundleState.Paired -> Icon(painterResource(Icons.completed), "Paired", Modifier.size(22.dp), tint = palette.green)
            else -> Switch(
                row.on, null, enabled = enabled,
                modifier = Modifier.testTag("pair-server-switch-$index"),
                colors = SwitchDefaults.colors(
                    checkedTrackColor = palette.accent, checkedThumbColor = palette.onAccent,
                    uncheckedTrackColor = palette.surface0, uncheckedThumbColor = palette.overlay, uncheckedBorderColor = palette.surface1,
                ),
            )
        }
    }
}
