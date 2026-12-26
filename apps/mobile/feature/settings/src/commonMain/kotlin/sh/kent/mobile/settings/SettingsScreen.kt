package sh.kent.mobile.settings

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.safeDrawingPadding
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
import pro.respawn.flowmvi.api.IntentReceiver
import pro.respawn.flowmvi.compose.dsl.subscribe
import pro.respawn.flowmvi.dsl.send
import sh.kent.mobile.domain.ConnectionFailure
import sh.kent.mobile.domain.Endpoint
import sh.kent.mobile.domain.settings.Brightness
import sh.kent.mobile.domain.settings.ClockFormat
import sh.kent.mobile.domain.settings.SettingsStorageFailure.Reason
import sh.kent.mobile.domain.settings.UISettings
import sh.kent.mobile.settings.resources.Res
import sh.kent.mobile.settings.resources.address_invalid
import sh.kent.mobile.settings.resources.address_rejected
import sh.kent.mobile.settings.resources.appearance
import sh.kent.mobile.settings.resources.clock_format
import sh.kent.mobile.settings.resources.clock_hours_12
import sh.kent.mobile.settings.resources.clock_hours_24
import sh.kent.mobile.settings.resources.connect
import sh.kent.mobile.settings.resources.connection_invalid_response
import sh.kent.mobile.settings.resources.connection_platform_blocked
import sh.kent.mobile.settings.resources.connection_rejected
import sh.kent.mobile.settings.resources.connection_success
import sh.kent.mobile.settings.resources.connection_unreachable
import sh.kent.mobile.settings.resources.connection_version_mismatch
import sh.kent.mobile.settings.resources.device_colors
import sh.kent.mobile.settings.resources.retry
import sh.kent.mobile.settings.resources.server
import sh.kent.mobile.settings.resources.server_address
import sh.kent.mobile.settings.resources.settings
import sh.kent.mobile.settings.resources.settings_access_error
import sh.kent.mobile.settings.resources.settings_corrupt_error
import sh.kent.mobile.settings.resources.settings_read_error
import sh.kent.mobile.settings.resources.settings_write_error
import sh.kent.mobile.settings.resources.system
import sh.kent.mobile.settings.resources.theme
import sh.kent.mobile.settings.resources.theme_dark
import sh.kent.mobile.settings.resources.theme_light
import sh.kent.mobile.ui.DestinationError
import sh.kent.mobile.ui.DestinationProgress
import sh.kent.mobile.ui.FormField
import sh.kent.mobile.ui.KentButton
import sh.kent.mobile.ui.KentSelector
import sh.kent.mobile.ui.SectionHeading
import sh.kent.mobile.ui.success
import sh.kent.mobile.ui.validationMessage

@Composable
fun SettingsScreen(container: SettingsContainer, supportsColors: Boolean): Unit = with(container.store) {
    val state by subscribe()
    when (val appearance = state.appearance) {
        is AppearanceState.Error -> DestinationError(appearance.exception.reason.message())
        is AppearanceState.Loading -> DestinationProgress()
        is AppearanceState.Content -> SettingsForm(state = state, appearance = appearance.preferences, supportsColors = supportsColors)
    }
}

@Composable
private fun Reason.message(): String = when (this) {
    Reason.Access -> stringResource(Res.string.settings_access_error)
    Reason.Read -> stringResource(Res.string.settings_read_error)
    Reason.Write -> stringResource(Res.string.settings_write_error)
    Reason.Corrupt -> stringResource(Res.string.settings_corrupt_error)
}

@Composable
context(_: IntentReceiver<SettingsIntent>)
private fun SettingsForm(state: SettingsState, appearance: UISettings, supportsColors: Boolean) = Column(
    modifier = Modifier.verticalScroll(rememberScrollState()).safeDrawingPadding().padding(20.dp),
    verticalArrangement = Arrangement.spacedBy(12.dp),
) {
    Text(text = stringResource(resource = Res.string.settings), style = MaterialTheme.typography.displayLarge)
    SectionHeading(label = stringResource(resource = Res.string.appearance))
    AppearanceControls(appearance = appearance, supportsColors = supportsColors)
    ServerControls(state = state)
}

@Composable
context(_: IntentReceiver<SettingsIntent>)
private fun ServerControls(state: SettingsState) {
    val connection = state.connection
    val address = state.address
    val rejectedAddressMessage = stringResource(Res.string.address_rejected)
    val invalidAddressMessage = stringResource(Res.string.address_invalid)
    SectionHeading(label = stringResource(resource = Res.string.server))
    FormField(
        label = stringResource(resource = Res.string.server_address),
        value = address.value,
        enabled = !state.connecting,
        error = address.validationMessage { error ->
            if (error is RejectedAddressEdit) rejectedAddressMessage else invalidAddressMessage
        },
        keyboardOptions = KeyboardOptions(autoCorrectEnabled = false, keyboardType = KeyboardType.Uri),
        change = { text ->
            // Rejected text can contain credentials; keep it out of the intent stream.
            when (val draft = Endpoint.classifyDraft(text)) {
                null -> SettingsIntent.AddressEdited.Rejected.send()
                else -> SettingsIntent.AddressEdited.Admitted(draft).send()
            }
        },
    )
    KentButton(
        label = stringResource(resource = if (connection is ConnectionStatus.Failed) Res.string.retry else Res.string.connect),
        enabled = !address.hasRejectedEdit,
        loading = state.connecting,
        onClick = { SettingsIntent.ConnectClicked.send() },
    )
    when (connection) {
        is ConnectionStatus.Idle, is ConnectionStatus.Connecting -> Unit
        is ConnectionStatus.Connected -> Text(
            text = stringResource(Res.string.connection_success, connection.version),
            color = MaterialTheme.colorScheme.success,
        )
        is ConnectionStatus.Failed -> Text(
            text = connection.failure.message(),
            color = MaterialTheme.colorScheme.error,
        )
    }
}

@Composable
private fun ConnectionFailure.message(): String = when (this) {
    is ConnectionFailure.VersionMismatch -> stringResource(Res.string.connection_version_mismatch, required)
    is ConnectionFailure.Unreachable -> stringResource(Res.string.connection_unreachable)
    is ConnectionFailure.InvalidResponse -> stringResource(Res.string.connection_invalid_response)
    is ConnectionFailure.Server -> stringResource(Res.string.connection_rejected)
    is ConnectionFailure.PlatformBlocked -> stringResource(Res.string.connection_platform_blocked)
}

@Composable
context(_: IntentReceiver<SettingsIntent>)
private fun AppearanceControls(appearance: UISettings, supportsColors: Boolean) {
    Text(text = stringResource(resource = Res.string.theme), style = MaterialTheme.typography.titleMedium)
    Row(horizontalArrangement = Arrangement.spacedBy(4.dp)) {
        Brightness.entries.forEach {
            val label = when (it) {
                Brightness.System -> Res.string.system
                Brightness.Light -> Res.string.theme_light
                Brightness.Dark -> Res.string.theme_dark
            }
            KentSelector(label = stringResource(resource = label), selected = appearance.brightness == it, select = { SettingsIntent.ThemeSelected(it).send() })
        }
    }
    Text(text = stringResource(resource = Res.string.clock_format), style = MaterialTheme.typography.titleMedium)
    Row(horizontalArrangement = Arrangement.spacedBy(4.dp)) {
        ClockFormat.entries.forEach {
            val label = when (it) {
                ClockFormat.System -> Res.string.system
                ClockFormat.Hours12 -> Res.string.clock_hours_12
                ClockFormat.Hours24 -> Res.string.clock_hours_24
            }
            KentSelector(
                label = stringResource(resource = label),
                selected = appearance.clock == it,
                select = { SettingsIntent.ClockFormatSelected(it).send() },
            )
        }
    }
    if (supportsColors) DeviceColorsSwitch(appearance.deviceColors)
}

@Composable
context(_: IntentReceiver<SettingsIntent>)
private fun DeviceColorsSwitch(checked: Boolean) = Row(
    modifier = Modifier.fillMaxWidth(),
    horizontalArrangement = Arrangement.SpaceBetween,
    verticalAlignment = Alignment.CenterVertically,
) {
    Text(text = stringResource(resource = Res.string.device_colors))
    Switch(checked = checked, onCheckedChange = { SettingsIntent.DeviceColorsChanged(it).send() })
}
