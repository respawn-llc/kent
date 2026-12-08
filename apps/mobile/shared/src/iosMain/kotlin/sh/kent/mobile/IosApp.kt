package sh.kent.mobile

import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.compose.ui.window.ComposeUIViewController
import kotlinx.cinterop.ExperimentalForeignApi
import platform.UIKit.UIViewController
import sh.kent.mobile.navigation.ShellRegion
import sh.kent.mobile.navigation.WindowFacts
import sh.kent.mobile.navigation.applicationNavigationContext

class IosApp(private val graph: AppGraph) {
    private val navigation = AppNavigation(applicationNavigationContext(), graph)

    @OptIn(ExperimentalForeignApi::class)
    fun viewController(regions: IosWindowRegions): UIViewController =
        ComposeUIViewController { App(graph, navigation, regions.facts) }
}

class IosWindowRegions {
    internal var facts by mutableStateOf(WindowFacts())
        private set

    fun update(division: ShellRegion?, foldable: Boolean, occlusions: List<ShellRegion>) {
        facts = WindowFacts(division = division, foldable = foldable, occlusions = occlusions)
    }
}
