package sh.kent.mobile

import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.material3.Surface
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
import com.arkivanov.decompose.ComponentContext
import androidx.compose.foundation.layout.Box
import androidx.compose.ui.Alignment
import androidx.compose.material3.Text
import androidx.compose.material3.NavigationRail
import androidx.compose.material3.NavigationBar
import sh.kent.mobile.navigation.AdaptiveNavigator
import sh.kent.mobile.navigation.AdaptiveShell
import sh.kent.mobile.navigation.Content
import sh.kent.mobile.navigation.WindowFacts
import sh.kent.mobile.settings.SettingsScreen
import sh.kent.mobile.ui.KentTextButton
import sh.kent.mobile.domain.ConnectionProbe

private data class AppearanceSnapshot(val read: PreferenceRead, val effective: Appearance)
internal data class PlatformAppearance(val use24Hour: Boolean, val deviceColors: ColorScheme?)

@Composable
internal expect fun platformAppearance(dark: Boolean): PlatformAppearance

@Composable
fun App(graph: AppGraph, context: ComponentContext, facts: WindowFacts, probe: ConnectionProbe = graph.client) {
    val navigator = remember(context) {
        AdaptiveNavigator(context, Destination.Kent, Destination.serializer(), Destination::paneEligible) { route, child ->
            route.create(child, graph, probe)
        }
    }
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
            Surface(modifier = Modifier.fillMaxSize()) {
                AdaptiveShell(navigator, facts, navigation = { rail ->
                    val controls: @Composable () -> Unit = {
                        KentTextButton("Settings") { navigator.open(Destination.Settings) }
                    }
                    if (rail) NavigationRail { controls() } else NavigationBar { controls() }
                }) { child ->
                    child.entry.Content {
                        when (child) {
                            is DestinationChild.Kent -> Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) { Text("Kent") }
                            is DestinationChild.Settings -> androidx.compose.foundation.layout.Column {
                                KentTextButton("Back", navigator::goBack)
                                SettingsScreen(child.container, graph.debug)
                            }
                        }
                    }
                }
            }
        }
    }
}
