package sh.kent.mobile

import com.arkivanov.decompose.ComponentContext
import kotlinx.serialization.Serializable
import sh.kent.mobile.domain.ConnectionProbe
import sh.kent.mobile.navigation.NavigationComponent
import sh.kent.mobile.settings.SettingsContainer

@Serializable
internal enum class Destination(val paneEligible: Boolean) {
    Kent(false),
    Settings(true),
    ;

    fun create(context: ComponentContext, graph: AppGraph, probe: ConnectionProbe): DestinationChild {
        val entry = NavigationComponent(context)
        return when (this) {
            Kent -> DestinationChild.Kent(entry)
            Settings -> DestinationChild.Settings(entry, entry.container(graph.settings::create, probe))
        }
    }
}

internal sealed interface DestinationChild {
    val entry: NavigationComponent
    data class Kent(override val entry: NavigationComponent) : DestinationChild
    data class Settings(override val entry: NavigationComponent, val container: SettingsContainer) : DestinationChild
}
