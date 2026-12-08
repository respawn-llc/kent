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
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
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
import sh.kent.mobile.ui.EffectiveUISettings
import sh.kent.mobile.ui.KentTextButton
import sh.kent.mobile.ui.KentTheme
import sh.kent.mobile.ui.LocalUISettings

@Composable
fun App(navigation: AppNavigation, facts: WindowFacts) {
    val navigator = navigation.navigator
    val preferences by navigation.uiSettings.collectAsState()
    val appearance = preferences.effective
    val dark = when (appearance.brightness) {
        Brightness.System -> isSystemInDarkTheme()
        Brightness.Light -> false
        Brightness.Dark -> true
    }
    val platform = platformAppearance(dark = dark)
    val use24Hour = when (appearance.clock) {
        ClockFormat.System -> platform.use24Hour
        ClockFormat.Hours12 -> false
        ClockFormat.Hours24 -> true
    }
    val effective = EffectiveUISettings(dark = dark, use24Hour = use24Hour, deviceColors = appearance.deviceColors && platform.deviceColors != null)
    CompositionLocalProvider(LocalUISettings provides effective) {
        KentTheme(dark = effective.dark, deviceColors = platform.deviceColors?.takeIf { effective.deviceColors }) {
            Surface(modifier = Modifier.fillMaxSize()) {
                AdaptiveShell(
                    navigator = navigator,
                    facts = facts,
                    navigation = { rail, wide ->
                        val controls: @Composable () -> Unit = {
                            KentTextButton(label = stringResource(Res.string.settings)) { navigator.open(Destination.Settings, wide) }
                        }
                        if (rail) NavigationRail { controls() } else NavigationBar { controls() }
                    },
                    back = { KentTextButton(label = stringResource(Res.string.back), onClick = it) },
                    modal = { navigation.modal.Host(paneWidth = it) },
                ) { child ->
                    child.entry.Content {
                        when (child) {
                            is DestinationChild.Kent -> Box(modifier = Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
                                Text(text = stringResource(Res.string.kent))
                            }
                            is DestinationChild.Settings -> SettingsScreen(
                                container = child.container,
                                preferences = preferences,
                                supportsColors = platform.deviceColors != null,
                            )
                        }
                    }
                }
            }
        }
    }
}
