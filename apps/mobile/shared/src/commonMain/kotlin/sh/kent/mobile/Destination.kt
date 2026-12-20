package sh.kent.mobile

import com.arkivanov.essenty.lifecycle.doOnDestroy
import kotlinx.serialization.Serializable
import sh.kent.mobile.navigation.ModalContent
import sh.kent.mobile.navigation.NavigationComponent
import sh.kent.mobile.settings.SettingsCheckpoint
import sh.kent.mobile.settings.SettingsContainer

@Serializable
internal sealed class Destination(val paneEligible: Boolean) {
    @Serializable
    data object Kent : Destination(false)

    @Serializable
    data object Settings : Destination(true)

    fun create(entry: NavigationComponent, settings: SettingsContainer.Factory): DestinationChild = when (this) {
        is Kent -> DestinationChild.Kent(entry)
        is Settings -> {
            val key = "settings"
            val serializer = SettingsCheckpoint.serializer()
            val container = settings.create(entry.scope, entry.stateKeeper.consume(key, serializer))
            // Essenty saves the admitted draft from the live entry when it snapshots navigation.
            entry.stateKeeper.register(key, serializer, container::checkpoint)
            entry.lifecycle.doOnDestroy { entry.stateKeeper.unregister(key) }
            DestinationChild.Settings(entry, container)
        }
    }
}

internal sealed interface DestinationChild {
    val entry: NavigationComponent
    data class Kent(override val entry: NavigationComponent) : DestinationChild
    data class Settings(override val entry: NavigationComponent, val container: SettingsContainer) : DestinationChild
}

@Serializable
internal sealed interface ModalDestination {
    fun create(entry: NavigationComponent): ModalContent

    @Serializable
    sealed interface Dialog : ModalDestination {
        override fun create(entry: NavigationComponent): ModalContent.Dialog
    }

    @Serializable
    sealed interface Sheet : ModalDestination {
        override fun create(entry: NavigationComponent): ModalContent.Sheet
    }
}
