package sh.kent.mobile

import kotlinx.serialization.Serializable
import sh.kent.mobile.domain.ConnectionProbe
import sh.kent.mobile.navigation.NavigationComponent
import sh.kent.mobile.navigation.ModalContent
import sh.kent.mobile.settings.SettingsContainer

@Serializable
internal sealed class Destination(val paneEligible: Boolean) {
    @Serializable
    data object Kent : Destination(false)

    @Serializable
    data object Settings : Destination(true)

    fun create(entry: NavigationComponent, graph: AppGraph, probe: ConnectionProbe): DestinationChild {
        return when (this) {
            Kent -> DestinationChild.Kent(entry)
            Settings -> DestinationChild.Settings(entry, graph.settings.create(entry.scope, probe))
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
