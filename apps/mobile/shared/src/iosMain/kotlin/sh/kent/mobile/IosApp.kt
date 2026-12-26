package sh.kent.mobile

import androidx.compose.ui.window.ComposeUIViewController
import co.touchlab.kermit.Logger
import dev.zacsweers.metro.AppScope
import dev.zacsweers.metro.DependencyGraph
import dev.zacsweers.metro.Provides
import dev.zacsweers.metro.createGraphFactory
import kotlinx.cinterop.ExperimentalForeignApi
import platform.UIKit.UIViewController
import sh.kent.mobile.arch.BuildFlags
import sh.kent.mobile.navigation.IosNavigationHost
import kotlin.experimental.ExperimentalNativeApi
import kotlin.native.Platform

@OptIn(ExperimentalNativeApi::class)
internal val iosBuildFlags = BuildFlags(Platform.isDebugBinary)

class IosApp {
    init {
        Logger.setTag("Kent")
    }

    private val graph = createGraphFactory<IosAppGraph.Factory>().create(iosBuildFlags)
    private val appearance = graph.appearance()

    @OptIn(ExperimentalForeignApi::class)
    fun viewController(): UIViewController {
        val host = IosNavigationHost()
        val navigation = graph.navigation.create(host.context)
        return ComposeUIViewController {
            host.Content {
                App(navigation = navigation, preferences = appearance)
            }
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
