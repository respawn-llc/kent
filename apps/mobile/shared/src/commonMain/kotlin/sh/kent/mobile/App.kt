package sh.kent.mobile

import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.material3.NavigationBar
import androidx.compose.material3.NavigationRail
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.getValue
import androidx.compose.runtime.produceState
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import org.jetbrains.compose.resources.stringResource
import sh.kent.mobile.domain.Brightness
import sh.kent.mobile.domain.ClockFormat
import sh.kent.mobile.navigation.AdaptiveShell
import sh.kent.mobile.navigation.WindowFacts
import sh.kent.mobile.resources.Res
import sh.kent.mobile.resources.back
import sh.kent.mobile.resources.kent
import sh.kent.mobile.resources.settings
import sh.kent.mobile.settings.SettingsScreen
import sh.kent.mobile.ui.AppearanceProjection
import sh.kent.mobile.ui.KentTextButton
import sh.kent.mobile.ui.KentTheme
import sh.kent.mobile.ui.LocalAppearance

@Composable
fun App(navigation: AppNavigation, facts: WindowFacts) {
    val navigator = navigation.navigator
    val snapshot by produceState(AppearanceSnapshot(), navigation) {
        with(navigation.appearance) { subscribe { states.collect { value = it } }.join() }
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
                AdaptiveShell(navigator, facts, navigation = { rail, wide ->
                    val controls: @Composable () -> Unit = {
                        KentTextButton(stringResource(Res.string.settings)) { navigator.open(Destination.Settings, wide) }
                    }
                    if (rail) NavigationRail { controls() } else NavigationBar { controls() }
                }, back = { KentTextButton(stringResource(Res.string.back), it) }, modal = { navigation.modal.Host(it) }) { child ->
                    child.entry.Content {
                        when (child) {
                            is DestinationChild.Kent -> Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) { Text(stringResource(Res.string.kent)) }
                            is DestinationChild.Settings -> SettingsScreen(child.container)
                        }
                    }
                }
            }
        }
    }
}
