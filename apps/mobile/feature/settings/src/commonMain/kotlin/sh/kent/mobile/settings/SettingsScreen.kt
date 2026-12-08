package sh.kent.mobile.settings

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp
import org.jetbrains.compose.resources.stringResource
import pro.respawn.flowmvi.compose.dsl.subscribe
import pro.respawn.flowmvi.dsl.send
import pro.respawn.kmmutils.inputforms.Input
import sh.kent.mobile.domain.Brightness
import sh.kent.mobile.domain.ClockFormat
import sh.kent.mobile.domain.Endpoint
import sh.kent.mobile.domain.UISettings
import sh.kent.mobile.settings.resources.Res
import sh.kent.mobile.settings.resources.address_invalid
import sh.kent.mobile.settings.resources.address_rejected
import sh.kent.mobile.settings.resources.appearance
import sh.kent.mobile.settings.resources.clock_format
import sh.kent.mobile.settings.resources.clock_hours_12
import sh.kent.mobile.settings.resources.clock_hours_24
import sh.kent.mobile.settings.resources.connect
import sh.kent.mobile.settings.resources.connection_encryption_required
import sh.kent.mobile.settings.resources.connection_invalid_response
import sh.kent.mobile.settings.resources.connection_rejected
import sh.kent.mobile.settings.resources.connection_success
import sh.kent.mobile.settings.resources.connection_unreachable
import sh.kent.mobile.settings.resources.connection_version_mismatch
import sh.kent.mobile.settings.resources.device_colors
import sh.kent.mobile.settings.resources.retry
import sh.kent.mobile.settings.resources.server
import sh.kent.mobile.settings.resources.server_address
import sh.kent.mobile.settings.resources.settings
import sh.kent.mobile.settings.resources.settings_error
import sh.kent.mobile.settings.resources.system
import sh.kent.mobile.settings.resources.theme
import sh.kent.mobile.settings.resources.theme_dark
import sh.kent.mobile.settings.resources.theme_light
import sh.kent.mobile.ui.DestinationError
import sh.kent.mobile.ui.DestinationProgress
import sh.kent.mobile.ui.KentButton
import sh.kent.mobile.ui.KentField
import sh.kent.mobile.ui.KentSelector
import sh.kent.mobile.ui.KentTextButton
import sh.kent.mobile.ui.LocalSuccessColor
import sh.kent.mobile.ui.SectionHeading
import sh.kent.mobile.ui.UISettingsRead

@Composable
fun SettingsScreen(container: SettingsContainer, preferences: UISettingsRead, supportsColors: Boolean): Unit = with(container.store) {
    val state by subscribe()
    SettingsContent(state = state, preferences = preferences, supportsColors = supportsColors) { it.send() }
}

@Composable
private fun SettingsContent(state: SettingsState, preferences: UISettingsRead, supportsColors: Boolean, dispatch: (SettingsIntent) -> Unit): Unit =
    when (preferences) {
        is UISettingsRead.Failed -> DestinationError(message = stringResource(Res.string.settings_error))
        UISettingsRead.Loading -> DestinationProgress()
        is UISettingsRead.Loaded -> when (state) {
            is SettingsState.Error -> DestinationError(message = stringResource(Res.string.settings_error)) {
                KentTextButton(label = stringResource(Res.string.retry)) { dispatch(SettingsIntent.Retry) }
            }
            is SettingsState.Content -> SettingsForm(
                state = state,
                appearance = preferences.effective,
                supportsColors = supportsColors,
                dispatch = dispatch,
            )
        }
    }

@Composable
private fun SettingsForm(state: SettingsState.Content, appearance: UISettings, supportsColors: Boolean, dispatch: (SettingsIntent) -> Unit) =
    Column(modifier = Modifier.verticalScroll(rememberScrollState()).padding(20.dp), verticalArrangement = Arrangement.spacedBy(12.dp)) {
        Text(text = stringResource(Res.string.settings), style = MaterialTheme.typography.displayLarge)
        SectionHeading(label = stringResource(Res.string.appearance))
        AppearanceControls(appearance = appearance, supportsColors = supportsColors, dispatch = dispatch)
        ServerControls(state = state, dispatch = dispatch)
    }

@Composable
private fun ServerControls(state: SettingsState.Content, dispatch: (SettingsIntent) -> Unit) {
    val connection = state.connection
    val address = state.address
    SectionHeading(label = stringResource(Res.string.server))
    KentField(
        label = stringResource(Res.string.server_address),
        value = address.input.value,
        enabled = !state.connecting,
        error = address.input.validationMessage(),
        keyboardOptions = KeyboardOptions(autoCorrectEnabled = false, keyboardType = KeyboardType.Uri),
    ) { text ->
        dispatch(SettingsIntent.Edit(Endpoint.classifyDraft(text)))
    }
    KentButton(
        label = stringResource(if (connection is ConnectionStatus.Failure) Res.string.retry else Res.string.connect),
        enabled = address is AddressEditor.Accepted,
        loading = state.connecting,
    ) { dispatch(SettingsIntent.Connect) }
    when (connection) {
        ConnectionStatus.Idle, ConnectionStatus.Connecting -> Unit
        is ConnectionStatus.Connected -> Text(
            text = stringResource(Res.string.connection_success, connection.version),
            color = LocalSuccessColor.current,
        )
        is ConnectionStatus.Failure -> Text(
            text = when (connection) {
                is ConnectionStatus.Failure.VersionMismatch -> stringResource(Res.string.connection_version_mismatch, connection.required)
                ConnectionStatus.Failure.Unreachable -> stringResource(Res.string.connection_unreachable)
                ConnectionStatus.Failure.InvalidResponse -> stringResource(Res.string.connection_invalid_response)
                ConnectionStatus.Failure.ServerRejected -> stringResource(Res.string.connection_rejected)
                ConnectionStatus.Failure.EncryptionRequired -> stringResource(Res.string.connection_encryption_required)
            },
            color = MaterialTheme.colorScheme.error,
        )
    }
}

@Composable
private fun Input.validationMessage(): String? = when (this) {
    is Input.Empty, is Input.Valid -> null
    is Input.Invalid -> stringResource(
        if (errors.first() is RejectedServerAddress) Res.string.address_rejected else Res.string.address_invalid,
    )
}

@Composable
private fun AppearanceControls(appearance: UISettings, supportsColors: Boolean, dispatch: (SettingsIntent) -> Unit) {
    Text(text = stringResource(Res.string.theme), style = MaterialTheme.typography.titleMedium)
    Row(horizontalArrangement = Arrangement.spacedBy(4.dp)) {
        Brightness.entries.forEach {
            val label = when (it) {
                Brightness.System -> Res.string.system
                Brightness.Light -> Res.string.theme_light
                Brightness.Dark -> Res.string.theme_dark
            }
            KentSelector(label = stringResource(label), selected = appearance.brightness == it) { dispatch(SettingsIntent.Theme(it)) }
        }
    }
    Text(text = stringResource(Res.string.clock_format), style = MaterialTheme.typography.titleMedium)
    Row(horizontalArrangement = Arrangement.spacedBy(4.dp)) {
        ClockFormat.entries.forEach {
            val label = when (it) {
                ClockFormat.System -> Res.string.system
                ClockFormat.Hours12 -> Res.string.clock_hours_12
                ClockFormat.Hours24 -> Res.string.clock_hours_24
            }
            KentSelector(label = stringResource(label), selected = appearance.clock == it) { dispatch(SettingsIntent.Clock(it)) }
        }
    }
    if (supportsColors) {
        Row(modifier = Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween, verticalAlignment = Alignment.CenterVertically) {
            Text(text = stringResource(Res.string.device_colors))
            Switch(checked = appearance.deviceColors, onCheckedChange = { dispatch(SettingsIntent.DeviceColors(it)) })
        }
    }
}
