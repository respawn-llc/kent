package sh.kent.mobile

import co.touchlab.kermit.Logger
import dev.zacsweers.metro.Assisted
import dev.zacsweers.metro.AssistedFactory
import dev.zacsweers.metro.AssistedInject
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.catch
import kotlinx.coroutines.launch
import sh.kent.mobile.domain.SettingsManager
import sh.kent.mobile.domain.SettingsStorageFailure
import sh.kent.mobile.domain.UISettings
import sh.kent.mobile.navigation.AdaptiveNavigator
import sh.kent.mobile.navigation.ModalNavigator
import sh.kent.mobile.navigation.NavigationComponent
import sh.kent.mobile.settings.SettingsContainer
import sh.kent.mobile.ui.UISettingsRead

class AppNavigation @AssistedInject internal constructor(
    @Assisted context: NavigationComponent,
    preferences: SettingsManager<UISettings>,
    settings: SettingsContainer.Factory,
) {
    @AssistedFactory
    internal fun interface Factory {
        fun create(context: NavigationComponent): AppNavigation
    }

    internal val modal = ModalNavigator(context, ModalDestination.serializer(), ModalDestination::create)
    private val settingsRead = MutableStateFlow<UISettingsRead>(UISettingsRead.Loading)
    internal val uiSettings = settingsRead.asStateFlow()
    internal val navigator = AdaptiveNavigator(context, Destination.Kent, Destination.serializer(), Destination::paneEligible) { route, child ->
        route.create(child, settings)
    }

    init {
        context.scope.launch {
            preferences.data.catch { cause ->
                if (cause !is SettingsStorageFailure) throw cause
                Logger.e(cause) { "Could not load UI settings" }
                settingsRead.value = UISettingsRead.Failed(settingsRead.value.effective)
            }.collect { settingsRead.value = UISettingsRead.Loaded(it) }
        }
    }
}
