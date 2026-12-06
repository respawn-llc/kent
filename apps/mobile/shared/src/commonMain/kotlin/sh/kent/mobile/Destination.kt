package sh.kent.mobile

import com.arkivanov.decompose.ComponentContext
import kotlinx.serialization.Serializable
import sh.kent.mobile.domain.ConnectionProbe
import sh.kent.mobile.navigation.NavigationComponent
import sh.kent.mobile.settings.SettingsContainer

@Serializable
internal sealed class Destination(val paneEligible: Boolean) {
    @Serializable
    data object Kent : Destination(false)

    @Serializable
    data object Settings : Destination(true)

    fun create(context: ComponentContext, graph: AppGraph, probe: ConnectionProbe): DestinationChild {
        val entry = NavigationComponent(context)
        return when (this) {
            Kent -> DestinationChild.Kent(entry)
            Settings -> DestinationChild.Settings(entry, entry.container { scope -> graph.settings.create(scope, probe) })
        }
    }
}

internal sealed interface DestinationChild {
    val entry: NavigationComponent
    data class Kent(override val entry: NavigationComponent) : DestinationChild
    data class Settings(override val entry: NavigationComponent, val container: SettingsContainer) : DestinationChild
}
