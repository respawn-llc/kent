package sh.kent.mobile

import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.compose.ui.window.ComposeUIViewController
import kotlinx.cinterop.ExperimentalForeignApi
import platform.UIKit.UIViewController
import sh.kent.mobile.arch.BuildMode
import sh.kent.mobile.database.DatabaseDrivers
import sh.kent.mobile.local.AppStorage
import sh.kent.mobile.navigation.ShellRegion
import sh.kent.mobile.navigation.WindowFacts
import sh.kent.mobile.navigation.applicationNavigationContext
import kotlin.experimental.ExperimentalNativeApi
import kotlin.native.Platform

class IosApp {
    @OptIn(ExperimentalNativeApi::class)
    private val navigation = appNavigationFactory(
        storage = AppStorage(),
        mode = if (Platform.isDebugBinary) BuildMode.Debug else BuildMode.Release,
        databases = DatabaseDrivers(),
    ).create(applicationNavigationContext())

    @OptIn(ExperimentalForeignApi::class)
    fun viewController(regions: IosWindowRegions): UIViewController = ComposeUIViewController {
        App(navigation = navigation, facts = regions.facts)
    }
}

class IosWindowRegions {
    internal var facts by mutableStateOf(WindowFacts())
        private set

    fun update(division: ShellRegion?, foldable: Boolean, occlusions: List<ShellRegion>) {
        facts = WindowFacts(division = division, foldable = foldable, occlusions = occlusions)
    }
}
