package sh.kent.mobile

import android.app.Application
import dev.zacsweers.metro.AppScope
import dev.zacsweers.metro.DependencyGraph
import dev.zacsweers.metro.Provides
import dev.zacsweers.metro.createGraphFactory
import sh.kent.mobile.arch.BuildMode
import sh.kent.mobile.navigation.NavigationComponent

fun createAndroidNavigation(application: Application, mode: BuildMode): (NavigationComponent) -> AppNavigation =
    createGraphFactory<AndroidAppGraph.Factory>().create(application, mode).navigationFactory()::create

@DependencyGraph(scope = AppScope::class, bindingContainers = [AppBindings::class])
internal interface AndroidAppGraph : AppGraph {
    @DependencyGraph.Factory
    fun interface Factory {
        fun create(@Provides application: Application, @Provides mode: BuildMode): AndroidAppGraph
    }
}
