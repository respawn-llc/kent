package sh.kent.mobile

import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.material3.NavigationBar
import androidx.compose.material3.NavigationRail
import androidx.compose.material3.Surface
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.ui.Modifier
import kotlinx.coroutines.flow.Flow
import org.jetbrains.compose.resources.stringResource
import sh.kent.mobile.domain.settings.Brightness
import sh.kent.mobile.domain.settings.ClockFormat
import sh.kent.mobile.domain.settings.UISettings
import sh.kent.mobile.navigation.AdaptiveShell
import sh.kent.mobile.resources.Res
import sh.kent.mobile.resources.back
import sh.kent.mobile.resources.settings
import sh.kent.mobile.ui.EffectiveUISettings
import sh.kent.mobile.ui.KentTextButton
import sh.kent.mobile.ui.KentTheme
import sh.kent.mobile.ui.LocalUISettings

@Composable
internal fun App(navigation: AppNavigation, preferences: Flow<UISettings>) {
    val navigator = navigation.navigator
    val appearance by preferences.collectAsState(initial = UISettings())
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
                    navigation = { rail, wide, insets ->
                        val controls: @Composable () -> Unit = {
                            KentTextButton(label = stringResource(Res.string.settings)) { navigator.open(Destination.Settings, wide) }
                        }
                        if (rail) NavigationRail(windowInsets = insets) { controls() } else NavigationBar(windowInsets = insets) { controls() }
                    },
                    back = { KentTextButton(label = stringResource(Res.string.back), onClick = it) },
                    modal = { navigation.modal.Host(paneWidth = it) },
                ) { page ->
                    page(platform.deviceColors != null)
                }
            }
        }
    }
}
