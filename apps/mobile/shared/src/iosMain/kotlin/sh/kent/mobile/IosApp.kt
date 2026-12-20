package sh.kent.mobile

import androidx.compose.ui.window.ComposeUIViewController
import dev.zacsweers.metro.AppScope
import dev.zacsweers.metro.DependencyGraph
import dev.zacsweers.metro.Provides
import dev.zacsweers.metro.createGraphFactory
import kotlinx.cinterop.ExperimentalForeignApi
import platform.UIKit.UIViewController
import sh.kent.mobile.arch.BuildFlags
import sh.kent.mobile.navigation.IosNavigationHost

class IosApp {
    private val graph = createGraphFactory<IosAppGraph.Factory>().create(BuildFlags.Current)
    private val host = IosNavigationHost()
    private val navigation = graph.navigationFactory().create(host.context)

    @OptIn(ExperimentalForeignApi::class)
    fun viewController(): UIViewController = ComposeUIViewController {
        host.Content {
            App(navigation = navigation, preferences = graph.uiSettings)
        }
    }
}

@DependencyGraph(scope = AppScope::class, bindingContainers = [AppBindings::class])
internal interface IosAppGraph : AppGraph {
    @DependencyGraph.Factory
    fun interface Factory {
        fun create(@Provides flags: BuildFlags): IosAppGraph
    }
}
