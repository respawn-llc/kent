package sh.kent.mobile

import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.darkColorScheme
import androidx.compose.material3.lightColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.ui.Modifier
import androidx.compose.runtime.getValue
import androidx.compose.runtime.produceState
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import kotlinx.coroutines.flow.catch
import sh.kent.mobile.domain.Appearance
import sh.kent.mobile.domain.Brightness
import sh.kent.mobile.domain.ClockFormat
import androidx.compose.material3.ColorScheme
import sh.kent.mobile.ui.AppearanceProjection
import sh.kent.mobile.ui.LocalAppearance
import sh.kent.mobile.ui.PreferenceRead
import sh.kent.mobile.ui.KentTheme

private data class AppearanceSnapshot(val read: PreferenceRead, val effective: Appearance)
internal data class PlatformAppearance(val use24Hour: Boolean, val deviceColors: ColorScheme?)

@Composable
internal expect fun platformAppearance(dark: Boolean): PlatformAppearance

@Composable
fun App(graph: AppGraph) {
    var attempt by remember(graph) { mutableIntStateOf(0) }
    val snapshot by produceState(AppearanceSnapshot(PreferenceRead.Loading, Appearance()), graph, attempt) {
        value = value.copy(read = PreferenceRead.Loading)
        graph.preferences.appearance.catch { value = value.copy(read = PreferenceRead.Failed(it) { attempt++ }) }
            .collect { value = AppearanceSnapshot(PreferenceRead.Loaded(it), it) }
    }
    val appearance = snapshot.effective
    val dark = when (appearance.brightness) {
        Brightness.System -> isSystemInDarkTheme()
        Brightness.Light -> false
        Brightness.Dark -> true
    }
    val platform = platformAppearance(dark)
    val use24Hour = when (appearance.clock) {
        ClockFormat.System -> platform.use24Hour
        ClockFormat.Hours12 -> false
        ClockFormat.Hours24 -> true
    }
    val projection = AppearanceProjection(snapshot.read, dark, use24Hour, platform.deviceColors != null)
    CompositionLocalProvider(LocalAppearance provides projection) {
        KentTheme(dark, platform.deviceColors?.takeIf { appearance.deviceColors }) {
            Surface(modifier = Modifier.fillMaxSize()) {}
        }
    }
}
