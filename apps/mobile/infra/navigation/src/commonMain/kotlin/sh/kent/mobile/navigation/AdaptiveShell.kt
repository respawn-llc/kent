package sh.kent.mobile.navigation

import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.RowScope
import androidx.compose.foundation.layout.WindowInsets
import androidx.compose.foundation.layout.absolutePadding
import androidx.compose.foundation.layout.consumeWindowInsets
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.safeDrawing
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.material3.adaptive.ExperimentalMaterial3AdaptiveApi
import androidx.compose.material3.adaptive.currentWindowAdaptiveInfoV2
import androidx.compose.material3.adaptive.layout.AnimatedPane
import androidx.compose.material3.adaptive.layout.ListDetailPaneScaffold
import androidx.compose.material3.adaptive.layout.ListDetailPaneScaffoldDefaults
import androidx.compose.material3.adaptive.layout.ListDetailPaneScaffoldRole
import androidx.compose.material3.adaptive.layout.PaneScaffoldDirective
import androidx.compose.material3.adaptive.layout.ThreePaneScaffoldDestinationItem
import androidx.compose.material3.adaptive.layout.calculatePaneScaffoldDirective
import androidx.compose.material3.adaptive.layout.calculatePaneScaffoldDirectiveWithTwoPanesOnMediumWidth
import androidx.compose.material3.adaptive.layout.calculateThreePaneScaffoldValue
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.SideEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.Rect
import androidx.compose.ui.layout.onSizeChanged
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalLayoutDirection
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.LayoutDirection
import androidx.compose.ui.unit.dp
import androidx.window.core.layout.WindowSizeClass
import com.arkivanov.decompose.extensions.compose.stack.Children
import com.arkivanov.decompose.extensions.compose.stack.animation.fade
import com.arkivanov.decompose.extensions.compose.stack.animation.stackAnimation
import com.arkivanov.decompose.extensions.compose.subscribeAsState
import com.arkivanov.decompose.router.stack.ChildStack
import com.arkivanov.essenty.backhandler.BackCallback
import com.arkivanov.essenty.backhandler.BackHandler

data class ShellRegion(val left: Float, val top: Float, val right: Float, val bottom: Float)

data class WindowFacts(
    val division: ShellRegion? = null,
    val foldable: Boolean = false,
    val occlusions: List<ShellRegion> = emptyList(),
)

@OptIn(ExperimentalMaterial3AdaptiveApi::class)
@Composable
fun <R : Any, T : Any> AdaptiveShell(
    navigator: AdaptiveNavigator<R, T>,
    facts: WindowFacts,
    navigation: @Composable (rail: Boolean, wide: Boolean) -> Unit,
    back: @Composable (() -> Unit) -> Unit,
    modal: @Composable (Dp) -> Unit = {},
    content: @Composable (T) -> Unit,
) {
    val window = shellLayout(facts)
    val wide = window.wide
    val first by navigator.primary.children.subscribeAsState()
    val slot by navigator.secondary.subscribeAsState()
    val secondary = slot.child?.instance
    val second = secondary?.children?.subscribeAsState()?.value
    val panes = remember(navigator, first, slot, second, wide) { navigator.presentation(wide) }
    val split = panes.side != null
    val goBack = { navigator.goBack(wide) }
    ShellBack(navigator.backHandler, navigator.canGoBack, goBack)

    val activePane = if (second == null) ListDetailPaneScaffoldRole.List else ListDetailPaneScaffoldRole.Detail
    val value = calculateThreePaneScaffoldValue(
        maxHorizontalPartitions = if (split) 2 else 1,
        adaptStrategies = ListDetailPaneScaffoldDefaults.adaptStrategies(),
        currentDestination = ThreePaneScaffoldDestinationItem(activePane, Unit),
    )
    var detailWidth by remember { mutableStateOf<Int?>(null) }
    val density = LocalDensity.current
    BoxWithConstraints(Modifier.fillMaxSize()) {
        ShellFrame(window, navigation, Modifier.fillMaxSize().reserveWindowRegions(facts.occlusions, maxWidth, maxHeight)) {
            ListDetailPaneScaffold(
                directive = if (split) window.directive else window.directive.copy(excludedBounds = emptyList()),
                value = value,
                modifier = Modifier.weight(1f),
                listPane = {
                    AnimatedPane {
                        PageStack(first, if (panes.mainBack && second == null) ({ back(goBack) }) else null, content = content)
                    }
                },
                detailPane = {
                    AnimatedPane {
                        if (second != null) {
                            key(secondary) {
                                PageStack(
                                    second,
                                    back = { back(goBack) },
                                    modifier = if (split) Modifier.onSizeChanged { detailWidth = it.width } else Modifier,
                                    content = content,
                                )
                            }
                        }
                    }
                },
            )
        }
        modal(
            if (wide) {
                val measured = if (split) detailWidth?.let { with(density) { it.toDp() } } else null
                minOf(maxWidth, measured ?: window.directive.defaultPanePreferredWidth)
            } else {
                maxWidth
            },
        )
    }
}

private data class ShellLayout(val directive: PaneScaffoldDirective, val rail: Boolean, val railAtStart: Boolean) {
    val wide get() = directive.maxHorizontalPartitions >= 2
}

@OptIn(ExperimentalMaterial3AdaptiveApi::class)
@Composable
private fun shellLayout(facts: WindowFacts): ShellLayout {
    val window = currentWindowAdaptiveInfoV2()
    val density = LocalDensity.current
    val nativeHinge = facts.division?.let {
        Rect(it.left * density.density, it.top * density.density, it.right * density.density, it.bottom * density.density)
    }
    val standard = calculatePaneScaffoldDirective(window)
    val hinges = nativeHinge?.let(::listOf) ?: standard.excludedBounds
    val directive = if (hinges.isEmpty()) standard else {
        calculatePaneScaffoldDirectiveWithTwoPanesOnMediumWidth(window).copy(excludedBounds = hinges)
    }
    val rail = window.windowSizeClass.isWidthAtLeastBreakpoint(WindowSizeClass.WIDTH_DP_MEDIUM_LOWER_BOUND)
    val railRight = facts.foldable || hinges.isNotEmpty() || window.windowPosture.hingeList.isNotEmpty()
    return ShellLayout(directive, rail, railAtStart = !railRight || LocalLayoutDirection.current == LayoutDirection.Rtl)
}

@Composable
private fun ShellFrame(
    layout: ShellLayout,
    navigation: @Composable (Boolean, Boolean) -> Unit,
    modifier: Modifier = Modifier,
    panes: @Composable RowScope.() -> Unit,
) {
    Column(modifier) {
        Row(Modifier.weight(1f)) {
            if (layout.rail && layout.railAtStart) navigation(true, layout.wide)
            panes()
            if (layout.rail && !layout.railAtStart) navigation(true, layout.wide)
        }
        if (!layout.rail) navigation(false, layout.wide)
    }
}

@Composable
private fun ShellBack(handler: BackHandler, enabled: Boolean, onBack: () -> Unit) {
    val latestBack by rememberUpdatedState(onBack)
    val callback = remember(handler) { BackCallback(isEnabled = false) { latestBack() } }
    DisposableEffect(handler, callback) {
        handler.register(callback)
        onDispose { handler.unregister(callback) }
    }
    SideEffect { callback.isEnabled = enabled }
}

@Composable
private fun <R : Any, T : Any> PageStack(
    stack: ChildStack<R, T>,
    back: (@Composable () -> Unit)?,
    modifier: Modifier = Modifier,
    content: @Composable (T) -> Unit,
) {
    Children(
        stack = stack,
        modifier = modifier.fillMaxSize(),
        animation = remember { stackAnimation(fade(), disableInputDuringAnimation = true) },
    ) { child ->
        Column(Modifier.fillMaxSize()) {
            back?.invoke()
            content(child.instance)
        }
    }
}

@Composable
private fun Modifier.reserveWindowRegions(occlusions: List<ShellRegion>, width: Dp, height: Dp): Modifier {
    if (occlusions.isEmpty()) return safeDrawingPadding()
    val density = LocalDensity.current
    val direction = LocalLayoutDirection.current
    val safe = WindowInsets.safeDrawing
    val drawable = with(density) {
        ShellRegion(
            left = safe.getLeft(this, direction).toDp().value,
            top = safe.getTop(this).toDp().value,
            right = width.value - safe.getRight(this, direction).toDp().value,
            bottom = height.value - safe.getBottom(this).toDp().value,
        )
    }
    val space = occlusions.fold(drawable, ShellRegion::clear)
    return absolutePadding(
        left = space.left.dp,
        top = space.top.dp,
        right = width - space.right.dp,
        bottom = height - space.bottom.dp,
    ).consumeWindowInsets(safe)
}

private fun ShellRegion.clear(obstruction: ShellRegion): ShellRegion {
    if (left >= obstruction.right || right <= obstruction.left || top >= obstruction.bottom || bottom <= obstruction.top) return this
    return listOf(
        copy(left = obstruction.right),
        copy(right = obstruction.left),
        copy(top = obstruction.bottom),
        copy(bottom = obstruction.top),
    ).maxBy { (it.right - it.left).coerceAtLeast(0f) * (it.bottom - it.top).coerceAtLeast(0f) }
}
