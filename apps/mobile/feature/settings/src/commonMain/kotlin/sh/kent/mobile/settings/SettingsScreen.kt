package sh.kent.mobile.settings

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.FilterChip
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.unit.dp
import pro.respawn.flowmvi.compose.dsl.subscribe
import sh.kent.mobile.domain.Appearance
import sh.kent.mobile.domain.Brightness
import sh.kent.mobile.domain.ClockFormat
import sh.kent.mobile.ui.DestinationError
import sh.kent.mobile.ui.DestinationProgress
import sh.kent.mobile.ui.LocalAppearance
import sh.kent.mobile.ui.PreferenceRead

@Composable
fun SettingsScreen(container: SettingsContainer) {
    val state by container.store.subscribe()
    val projection = LocalAppearance.current
    val read = projection.read
    LaunchedEffect(container, read) {
        container.store.intent(when (read) {
            PreferenceRead.Loading -> SettingsIntent.Reading
            is PreferenceRead.Loaded -> SettingsIntent.Loaded
            is PreferenceRead.Failed -> SettingsIntent.Failed(read.cause)
        })
    }
    when {
        state is SettingsState.Error || read is PreferenceRead.Failed -> DestinationError {
            if (read is PreferenceRead.Failed) read.retry() else container.store.intent(SettingsIntent.Loaded)
        }
        state is SettingsState.Loading || read !is PreferenceRead.Loaded -> DestinationProgress()
        else -> Column(
            modifier = Modifier.verticalScroll(rememberScrollState()).padding(20.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            Text("Settings", style = MaterialTheme.typography.displayLarge)
            Text("Appearance", style = MaterialTheme.typography.displayMedium)
            AppearanceControls(read.appearance, projection.supportsDeviceColors, container)
        }
    }
}

@Composable
private fun AppearanceControls(appearance: Appearance, supportsColors: Boolean, container: SettingsContainer) {
    Text("Theme", style = MaterialTheme.typography.titleMedium)
    Row(horizontalArrangement = Arrangement.spacedBy(4.dp)) {
        Brightness.entries.forEach {
            FilterChip(appearance.brightness == it, { container.store.intent(SettingsIntent.Theme(it)) }, { Text(it.name) })
        }
    }
    Text("Clock format", style = MaterialTheme.typography.titleMedium)
    Row(horizontalArrangement = Arrangement.spacedBy(4.dp)) {
        ClockFormat.entries.forEach {
            val label = when (it) {
                ClockFormat.System -> "System"
                ClockFormat.Hours12 -> "12-hour"
                ClockFormat.Hours24 -> "24-hour"
            }
            FilterChip(appearance.clock == it, { container.store.intent(SettingsIntent.Clock(it)) }, { Text(label) })
        }
    }
    if (supportsColors) {
        Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween, verticalAlignment = Alignment.CenterVertically) {
            Text("Device colors")
            Switch(appearance.deviceColors, { container.store.intent(SettingsIntent.DeviceColors(it)) })
        }
    }
}
