package sh.kent.mobile

import dev.zacsweers.metro.AppScope
import dev.zacsweers.metro.DependencyGraph
import dev.zacsweers.metro.Provides
import dev.zacsweers.metro.createGraphFactory
import sh.kent.mobile.arch.BuildMode
import sh.kent.mobile.arch.StoreBindings
import sh.kent.mobile.domain.PrivateSettings
import sh.kent.mobile.domain.SettingsManager
import sh.kent.mobile.local.AppStorage
import sh.kent.mobile.local.LocalBindings
import sh.kent.mobile.local.PrivateBindings
import sh.kent.mobile.settings.data.SettingsBindings

@DependencyGraph(
    scope = AppScope::class,
    bindingContainers = [LocalBindings::class, PrivateBindings::class, SettingsBindings::class, StoreBindings::class],
)
internal interface AppGraph {
    val navigation: AppNavigation.Factory
    val privateSettings: SettingsManager<PrivateSettings>

    @DependencyGraph.Factory
    fun interface Factory {
        fun create(@Provides storage: AppStorage, @Provides mode: BuildMode): AppGraph
    }
}

internal fun appNavigationFactory(storage: AppStorage, mode: BuildMode): AppNavigation.Factory =
    createGraphFactory<AppGraph.Factory>().create(storage, mode).navigation
