package sh.kent.mobile

import dev.zacsweers.metro.DependencyGraph
import dev.zacsweers.metro.Provides
import dev.zacsweers.metro.createGraphFactory
import sh.kent.mobile.domain.AppearanceRepository
import sh.kent.mobile.settings.data.StoredAppearance
import sh.kent.mobile.settings.SettingsContainer
import sh.kent.mobile.arch.StoreConfiguration
import sh.kent.mobile.domain.ConnectionProbe
import sh.kent.mobile.network.KentClient

@DependencyGraph
interface AppGraph {
    val preferences: AppearanceRepository
    val settings: SettingsContainer.Factory
    val client: ConnectionProbe
    val debug: Boolean

    @DependencyGraph.Factory
    fun interface Factory {
        fun create(
            @Provides preferences: AppearanceRepository,
            @Provides configuration: StoreConfiguration,
            @Provides client: ConnectionProbe,
            @Provides debug: Boolean,
        ): AppGraph
    }
}

fun createAppGraph(directory: String, debug: Boolean): AppGraph =
    createGraphFactory<AppGraph.Factory>().create(StoredAppearance(directory), StoreConfiguration(debug), KentClient(debug), debug)
