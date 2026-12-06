package sh.kent.mobile

import dev.zacsweers.metro.DependencyGraph
import dev.zacsweers.metro.Provides
import dev.zacsweers.metro.createGraphFactory
import sh.kent.mobile.domain.AppearanceRepository
import sh.kent.mobile.settings.data.StoredAppearance

@DependencyGraph
interface AppGraph {
    val preferences: AppearanceRepository

    @DependencyGraph.Factory
    fun interface Factory {
        fun create(@Provides preferences: AppearanceRepository): AppGraph
    }
}

fun createAppGraph(directory: String): AppGraph =
    createGraphFactory<AppGraph.Factory>().create(StoredAppearance(directory))
