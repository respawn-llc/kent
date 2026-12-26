package sh.kent.mobile

import android.app.Application
import androidx.compose.runtime.Composable
import co.touchlab.kermit.Logger
import dev.zacsweers.metro.AppScope
import dev.zacsweers.metro.DependencyGraph
import dev.zacsweers.metro.Provides
import dev.zacsweers.metro.createGraphFactory
import sh.kent.mobile.arch.BuildFlags

class AndroidApp(application: Application, flags: BuildFlags) {
    init {
        Logger.setTag("Kent")
    }

    private val graph = createGraphFactory<AndroidAppGraph.Factory>().create(application, flags)
    private val appearance = graph.appearance()
    val createNavigation = graph.navigation::create

    @Composable
    fun Content(navigation: AppNavigation) = App(navigation = navigation, preferences = appearance)
}

@DependencyGraph(scope = AppScope::class, bindingContainers = [AppBindings::class])
internal interface AndroidAppGraph : AppGraph {
    @DependencyGraph.Factory
    fun interface Factory {
        fun create(@Provides application: Application, @Provides flags: BuildFlags): AndroidAppGraph
    }
}
