package sh.kent.mobile.navigation

import androidx.activity.ComponentActivity
import androidx.compose.material3.adaptive.ExperimentalMaterial3AdaptiveApi
import androidx.compose.material3.adaptive.currentWindowAdaptiveInfoV2
import androidx.compose.material3.adaptive.layout.calculatePaneScaffoldDirective
import androidx.compose.material3.adaptive.layout.calculatePaneScaffoldDirectiveWithTwoPanesOnMediumWidth
import androidx.compose.runtime.Composable
import androidx.compose.ui.platform.LocalLayoutDirection
import androidx.compose.ui.unit.LayoutDirection
import androidx.compose.ui.unit.dp
import androidx.window.core.layout.WindowSizeClass
import com.arkivanov.decompose.retainedComponent

fun <T> ComponentActivity.retainedNavigation(factory: (NavigationComponent) -> T): T = retainedComponent { factory(NavigationComponent(it)) }

@OptIn(ExperimentalMaterial3AdaptiveApi::class)
@Composable
internal actual fun shellLayout(): ShellLayout {
    val window = currentWindowAdaptiveInfoV2()
    val standard = calculatePaneScaffoldDirective(window)
    val directive = if (standard.excludedBounds.isEmpty()) standard else calculatePaneScaffoldDirectiveWithTwoPanesOnMediumWidth(window)
    val rail = window.windowSizeClass.isWidthAtLeastBreakpoint(WindowSizeClass.WIDTH_DP_MEDIUM_LOWER_BOUND)
    val railOnRight = window.windowPosture.hingeList.isNotEmpty()
    return ShellLayout(
        directive = directive.copy(
            maxHorizontalPartitions = directive.maxHorizontalPartitions.coerceAtMost(2),
            maxVerticalPartitions = 1,
            verticalPartitionSpacerSize = 0.dp,
        ),
        rail = rail,
        railAtStart = !railOnRight || LocalLayoutDirection.current == LayoutDirection.Rtl,
        equalWidths = false,
    )
}
