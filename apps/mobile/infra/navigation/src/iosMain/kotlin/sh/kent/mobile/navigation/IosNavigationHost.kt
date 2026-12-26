package sh.kent.mobile.navigation

import androidx.compose.material3.adaptive.ExperimentalMaterial3AdaptiveApi
import androidx.compose.material3.adaptive.currentWindowAdaptiveInfoV2
import androidx.compose.material3.adaptive.layout.PaneScaffoldDirective
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.ui.platform.LocalWindowInfo
import androidx.window.core.layout.WindowSizeClass
import com.arkivanov.decompose.DefaultComponentContext
import com.arkivanov.decompose.ExperimentalDecomposeApi
import com.arkivanov.decompose.extensions.compose.stack.animation.predictiveback.PredictiveBackGestureOverlay
import com.arkivanov.essenty.backhandler.BackDispatcher
import com.arkivanov.essenty.lifecycle.ApplicationLifecycle

class IosNavigationHost {
    private val backDispatcher = BackDispatcher()
    private val lifecycle = ApplicationLifecycle()
    val context = NavigationComponent(DefaultComponentContext(lifecycle, backHandler = backDispatcher))

    @OptIn(ExperimentalDecomposeApi::class)
    @Composable
    fun Content(content: @Composable () -> Unit) {
        DisposableEffect(this) {
            onDispose(lifecycle::destroy)
        }
        PredictiveBackGestureOverlay(
            backDispatcher = backDispatcher,
            backIcon = null,
            content = content,
        )
    }
}

@OptIn(ExperimentalMaterial3AdaptiveApi::class)
@Composable
internal actual fun shellLayout(): ShellLayout {
    val size = LocalWindowInfo.current.containerSize
    val landscape = size.width > size.height
    val window = currentWindowAdaptiveInfoV2()
    return ShellLayout(
        directive = PaneScaffoldDirective.Default.copy(maxHorizontalPartitions = if (landscape) 2 else 1),
        rail = window.windowSizeClass.isWidthAtLeastBreakpoint(WindowSizeClass.WIDTH_DP_MEDIUM_LOWER_BOUND),
        railAtStart = true,
        equalWidths = true,
    )
}
