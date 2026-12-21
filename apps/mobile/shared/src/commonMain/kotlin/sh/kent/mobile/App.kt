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
import androidx.compose.runtime.remember
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import co.touchlab.kermit.Logger
import kotlinx.coroutines.flow.catch
import org.jetbrains.compose.resources.stringResource
import sh.kent.mobile.domain.settings.Brightness
import sh.kent.mobile.domain.settings.ClockFormat
import sh.kent.mobile.domain.settings.SettingsManager
import sh.kent.mobile.domain.settings.SettingsStorageFailure
import sh.kent.mobile.domain.settings.UISettings
import sh.kent.mobile.navigation.AdaptiveShell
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
internal fun App(navigation: AppNavigation, preferences: SettingsManager<UISettings>) {
    val navigator = navigation.navigator
    val effectivePreferences = remember(preferences) {
        preferences.data.catch { cause ->
            if (cause !is SettingsStorageFailure) throw cause
            Logger.e(cause) { "Could not load UI settings" }
            emit(UISettings())
        }
    }
    val appearance by effectivePreferences.collectAsState(initial = UISettings())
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
                ) { child ->
                    child.entry.Content {
                        when (child) {
                            is DestinationChild.Kent -> Box(modifier = Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
                                Text(text = stringResource(Res.string.kent))
                            }
                            is DestinationChild.Settings -> SettingsScreen(
                                container = child.container,
                                supportsColors = platform.deviceColors != null,
                            )
                        }
                    }
                }
            }
        }
    }
}
