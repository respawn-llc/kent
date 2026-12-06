package sh.kent.mobile

import dev.zacsweers.metro.DependencyGraph
import dev.zacsweers.metro.Provides
import dev.zacsweers.metro.createGraphFactory
import sh.kent.mobile.domain.AppearanceRepository
import sh.kent.mobile.settings.data.StoredAppearance
import sh.kent.mobile.settings.SettingsContainer
import sh.kent.mobile.arch.StoreConfiguration

@DependencyGraph
interface AppGraph {
    val preferences: AppearanceRepository
    val settings: SettingsContainer.Factory

    @DependencyGraph.Factory
    fun interface Factory {
        fun create(@Provides preferences: AppearanceRepository, @Provides configuration: StoreConfiguration): AppGraph
    }
}

fun createAppGraph(directory: String, debug: Boolean): AppGraph =
    createGraphFactory<AppGraph.Factory>().create(StoredAppearance(directory), StoreConfiguration(debug))
