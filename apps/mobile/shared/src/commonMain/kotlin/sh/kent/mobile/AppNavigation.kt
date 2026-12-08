package sh.kent.mobile

import dev.zacsweers.metro.Assisted
import dev.zacsweers.metro.AssistedFactory
import dev.zacsweers.metro.AssistedInject
import sh.kent.mobile.arch.StoreConfiguration
import sh.kent.mobile.domain.AppearanceRepository
import sh.kent.mobile.navigation.AdaptiveNavigator
import sh.kent.mobile.navigation.ModalNavigator
import sh.kent.mobile.navigation.NavigationComponent
import sh.kent.mobile.settings.SettingsContainer

class AppNavigation @AssistedInject internal constructor(
    @Assisted context: NavigationComponent,
    configuration: StoreConfiguration,
    preferences: AppearanceRepository,
    settings: SettingsContainer.Factory,
) {
    @AssistedFactory
    internal fun interface Factory {
        fun create(context: NavigationComponent): AppNavigation
    }

    internal val modal = ModalNavigator(context, ModalDestination.serializer(), ModalDestination::create)
    internal val appearance = appearanceReader(context.scope, configuration, preferences)
    internal val navigator = AdaptiveNavigator(context, Destination.Kent, Destination.serializer(), Destination::paneEligible) { route, child ->
        route.create(child, settings)
    }
}
