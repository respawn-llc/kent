package sh.kent.mobile.navigation

import androidx.compose.foundation.gestures.Orientation
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.RowScope
import androidx.compose.foundation.layout.absolutePadding
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.material3.MaterialTheme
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
import androidx.compose.ui.layout.onGloballyPositioned
import androidx.compose.ui.layout.onSizeChanged
import androidx.compose.ui.layout.positionInWindow
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalLayoutDirection
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.LayoutDirection
import androidx.window.core.layout.WindowSizeClass
import com.arkivanov.decompose.Child
import com.arkivanov.decompose.extensions.compose.stack.Children
import com.arkivanov.decompose.extensions.compose.stack.animation.fade
import com.arkivanov.decompose.extensions.compose.stack.animation.stackAnimation
import com.arkivanov.decompose.extensions.compose.subscribeAsState
import com.arkivanov.decompose.router.stack.ChildStack
import com.arkivanov.essenty.backhandler.BackCallback
import com.arkivanov.essenty.backhandler.BackHandler

data class ShellRegion(val left: Float, val top: Float, val right: Float, val bottom: Float)

data class WindowFacts(val division: ShellRegion? = null, val foldable: Boolean = false, val occlusions: List<ShellRegion> = emptyList())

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
    val secondary = slot.child
    val second = secondary?.instance?.children?.subscribeAsState()?.value
    val panes = remember(navigator, first, slot, second, wide) { navigator.presentation(wide) }
    val split = panes.side != null
    val goBack = { navigator.goBack(split) }
    ShellBack(navigator.backHandler, navigator.canGoBack, goBack)

    val activePane = if (second == null) ListDetailPaneScaffoldRole.List else ListDetailPaneScaffoldRole.Detail
    val value = calculateThreePaneScaffoldValue(
        maxHorizontalPartitions = if (split) 2 else 1,
        adaptStrategies = ListDetailPaneScaffoldDefaults.adaptStrategies(),
        currentDestination = ThreePaneScaffoldDestinationItem(activePane, Unit),
    )
    var detailWidth by remember { mutableStateOf<Int?>(null) }
    val density = LocalDensity.current
    val occlusions = facts.occlusions.map { it.inPixels(density.density) }
    BoxWithConstraints(Modifier.fillMaxSize()) {
        ShellFrame(window, navigation, occlusions) {
            ListDetailPaneScaffold(
                directive = if (split) window.directive else window.directive.copy(excludedBounds = emptyList()),
                value = value,
                modifier = Modifier.weight(1f),
                listPane = {
                    AnimatedPane {
                        AvoidOcclusions(occlusions, Modifier.fillMaxSize()) {
                            val backButton: (@Composable () -> Unit)? = if (panes.mainBack && second == null) {
                                { back(goBack) }
                            } else {
                                null
                            }
                            PageStack(first, backButton, content = content)
                        }
                    }
                },
                detailPane = {
                    AnimatedPane {
                        DetailPaneContent(secondary, second) { entry, stack ->
                            val pane = Modifier.fillMaxSize()
                            AvoidOcclusions(occlusions, if (split) pane.onSizeChanged { detailWidth = it.width } else pane) {
                                PageStack(stack, back = {
                                    back { if (navigator.secondary.value.child?.instance === entry.instance) goBack() }
                                }, content = content)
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
    val nativeHinge = facts.division?.inPixels(density.density)
    val standard = calculatePaneScaffoldDirective(window)
    val hinges = nativeHinge?.let(::listOf) ?: standard.excludedBounds
    val directive = if (hinges.isEmpty()) {
        standard
    } else {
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
    occlusions: List<Rect>,
    panes: @Composable RowScope.() -> Unit,
) {
    val rail: @Composable () -> Unit = {
        AvoidOcclusions(occlusions, axis = Orientation.Vertical) { navigation(true, layout.wide) }
    }
    Column(Modifier.fillMaxSize().safeDrawingPadding()) {
        Row(Modifier.weight(1f)) {
            if (layout.rail && layout.railAtStart) rail()
            panes()
            if (layout.rail && !layout.railAtStart) rail()
        }
        if (!layout.rail) {
            AvoidOcclusions(occlusions, axis = Orientation.Horizontal) { navigation(false, layout.wide) }
        }
    }
}

@Composable
private fun ShellBack(handler: BackHandler, enabled: Boolean, onBack: () -> Unit) {
    if (!enabled) return
    val latestBack by rememberUpdatedState(onBack)
    DisposableEffect(handler) {
        val callback = BackCallback { latestBack() }
        handler.register(callback)
        onDispose { handler.unregister(callback) }
    }
}

@Composable
private fun <R : Any, T : Any> DetailPaneContent(
    entry: Child.Created<R, PaneStack<R, T>>?,
    stack: ChildStack<R, T>?,
    content: @Composable (Child.Created<R, PaneStack<R, T>>, ChildStack<R, T>) -> Unit,
) {
    // AnimatedPane releases this render data when its exit composition is disposed.
    var outgoing by remember { mutableStateOf<Pair<Child.Created<R, PaneStack<R, T>>, ChildStack<R, T>>?>(null) }
    val active = if (entry != null && stack != null) entry to stack else null
    if (active != null) SideEffect { outgoing = active }
    val (renderedEntry, renderedStack) = active ?: outgoing ?: return
    key(renderedEntry.instance) {
        content(renderedEntry, renderedStack)
    }
}

@Composable
private fun <R : Any, T : Any> PageStack(stack: ChildStack<R, T>, back: (@Composable () -> Unit)?, content: @Composable (T) -> Unit) {
    val motion = MaterialTheme.motionScheme
    Children(
        stack = stack,
        modifier = Modifier.fillMaxSize(),
        animation = remember(motion) { stackAnimation(fade(motion.defaultEffectsSpec()), disableInputDuringAnimation = true) },
    ) { child ->
        Column(Modifier.fillMaxSize()) {
            back?.invoke()
            content(child.instance)
        }
    }
}

@Composable
private fun AvoidOcclusions(occlusions: List<Rect>, modifier: Modifier = Modifier, axis: Orientation? = null, content: @Composable () -> Unit) {
    val density = LocalDensity.current
    var bounds by remember { mutableStateOf<Rect?>(null) }
    val trackBounds = if (occlusions.isEmpty()) {
        Modifier
    } else {
        Modifier.onGloballyPositioned { coordinates ->
            val (x, y) = coordinates.positionInWindow()
            bounds = Rect(x, y, x + coordinates.size.width, y + coordinates.size.height)
        }
    }
    Box(modifier.then(trackBounds)) {
        val area = bounds
        val clear = area?.let { occlusions.fold(it) { available, obstruction -> available.avoid(obstruction, axis) } }
        val padding = if (area == null || clear == null || clear == area) {
            Modifier
        } else {
            with(density) {
                Modifier.absolutePadding(
                    left = (clear.left - area.left).toDp(),
                    top = (clear.top - area.top).toDp(),
                    right = (area.right - clear.right).toDp(),
                    bottom = (area.bottom - clear.bottom).toDp(),
                )
            }
        }
        Box(padding) { content() }
    }
}

private fun ShellRegion.inPixels(density: Float): Rect = Rect(left * density, top * density, right * density, bottom * density)

private fun Rect.avoid(obstruction: Rect, axis: Orientation?): Rect {
    if (!overlaps(obstruction)) return this
    return buildList {
        if (axis != Orientation.Vertical) {
            add(copy(left = obstruction.right.coerceAtMost(right)))
            add(copy(right = obstruction.left.coerceAtLeast(left)))
        }
        if (axis != Orientation.Horizontal) {
            add(copy(top = obstruction.bottom.coerceAtMost(bottom)))
            add(copy(bottom = obstruction.top.coerceAtLeast(top)))
        }
    }.maxBy { it.width * it.height }
}
