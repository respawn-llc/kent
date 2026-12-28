package sh.kent.mobile.navigation

import androidx.compose.animation.core.animate
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.RowScope
import androidx.compose.foundation.layout.WindowInsets
import androidx.compose.foundation.layout.WindowInsetsSides
import androidx.compose.foundation.layout.consumeWindowInsets
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.only
import androidx.compose.foundation.layout.safeDrawing
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.adaptive.ExperimentalMaterial3AdaptiveApi
import androidx.compose.material3.adaptive.layout.AnimatedPane
import androidx.compose.material3.adaptive.layout.ListDetailPaneScaffold
import androidx.compose.material3.adaptive.layout.ListDetailPaneScaffoldDefaults
import androidx.compose.material3.adaptive.layout.ListDetailPaneScaffoldRole
import androidx.compose.material3.adaptive.layout.MutableThreePaneScaffoldState
import androidx.compose.material3.adaptive.layout.ThreePaneScaffoldDestinationItem
import androidx.compose.material3.adaptive.layout.ThreePaneScaffoldRole
import androidx.compose.material3.adaptive.layout.ThreePaneScaffoldValue
import androidx.compose.material3.adaptive.layout.calculateThreePaneScaffoldValue
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.layout.onSizeChanged
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.unit.Dp
import com.arkivanov.decompose.ExperimentalDecomposeApi
import com.arkivanov.decompose.extensions.compose.stack.Children
import com.arkivanov.decompose.extensions.compose.stack.animation.fade
import com.arkivanov.decompose.extensions.compose.stack.animation.plus
import com.arkivanov.decompose.extensions.compose.stack.animation.predictiveback.predictiveBackAnimation
import com.arkivanov.decompose.extensions.compose.stack.animation.scale
import com.arkivanov.decompose.extensions.compose.stack.animation.stackAnimation
import com.arkivanov.decompose.extensions.compose.subscribeAsState
import com.arkivanov.decompose.router.stack.ChildStack
import com.arkivanov.decompose.router.stack.pop
import com.arkivanov.essenty.backhandler.BackCallback
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.launch

@OptIn(ExperimentalMaterial3AdaptiveApi::class)
@Composable
fun <R : Any, T : Any> AdaptiveShell(
    navigator: AdaptiveNavigator<R, T>,
    navigation: @Composable (rail: Boolean, wide: Boolean, insets: WindowInsets) -> Unit,
    modal: @Composable (Dp) -> Unit = {},
    content: @Composable (T) -> Unit,
) {
    val window = shellLayout()
    val first by navigator.primary.children.subscribeAsState()
    val slot by navigator.secondary.subscribeAsState()
    val secondary = slot.child?.instance
    val second = secondary?.children?.subscribeAsState()?.value
    val split = navigator.showsSideBySide(window.wide, first.active.configuration, second?.active?.configuration)
    val detailCanPop = split && second?.backStack?.isNotEmpty() == true
    val primaryOnly = paneValue(ListDetailPaneScaffoldRole.List, 1)
    val value = if (second == null) primaryOnly else paneValue(ListDetailPaneScaffoldRole.Detail, if (split) 2 else 1)
    val scaffold = remember { MutableThreePaneScaffoldState(value) }
    PaneExitEffect(
        scaffold = scaffold,
        visible = value,
        primaryOnly = primaryOnly,
        owner = secondary,
        canPop = detailCanPop,
    ) {
        if (secondary != null) navigator.dismissSecondary(secondary)
    }
    var detailWidth by remember(secondary, split) { mutableStateOf<Dp?>(null) }
    val density = LocalDensity.current
    BoxWithConstraints(Modifier.fillMaxSize()) {
        ShellFrame(window, navigation) {
            val equalWidths = window.equalWidths && split
            ListDetailPaneScaffold(
                directive = window.paneDirective(split),
                scaffoldState = scaffold,
                modifier = Modifier.weight(1f),
                listPane = {
                    AnimatedPane(if (equalWidths) Modifier.preferredWidth(0.5f) else Modifier) {
                        PageStack(navigator.primary, first, content)
                    }
                },
                detailPane = {
                    AnimatedPane(if (equalWidths) Modifier.preferredWidth(0.5f) else Modifier) {
                        if (secondary != null && second != null) {
                            DetailStack(
                                owner = secondary,
                                stack = second,
                                measureWidth = split,
                                onWidthChanged = { detailWidth = with(density) { it.toDp() } },
                                content = content,
                            )
                        }
                    }
                },
            )
        }
        modal(window.modalWidth(maxWidth, detailWidth))
    }
}

@OptIn(ExperimentalMaterial3AdaptiveApi::class)
private fun ShellLayout.modalWidth(available: Dp, detail: Dp?): Dp = if (wide) minOf(available, detail ?: directive.defaultPanePreferredWidth) else available

@Composable
private fun <R : Any, T : Any> DetailStack(
    owner: PaneStack<R, T>,
    stack: ChildStack<R, T>,
    measureWidth: Boolean,
    onWidthChanged: (Int) -> Unit,
    content: @Composable (T) -> Unit,
): Unit = key(owner) {
    val modifier = if (measureWidth) Modifier.onSizeChanged { onWidthChanged(it.width) } else Modifier
    Box(modifier) {
        PageStack(owner, stack, content)
    }
}

@OptIn(ExperimentalMaterial3AdaptiveApi::class)
private fun paneValue(role: ThreePaneScaffoldRole, partitions: Int) = calculateThreePaneScaffoldValue(
    maxHorizontalPartitions = partitions,
    adaptStrategies = ListDetailPaneScaffoldDefaults.adaptStrategies(),
    currentDestination = ThreePaneScaffoldDestinationItem(role, Unit),
)

private sealed interface PaneExit {
    data object Idle : PaneExit
    data class Seeking(val fraction: Float) : PaneExit
    data object Committed : PaneExit
}

@OptIn(ExperimentalMaterial3AdaptiveApi::class)
@Composable
private fun PaneExitEffect(
    scaffold: MutableThreePaneScaffoldState,
    visible: ThreePaneScaffoldValue,
    primaryOnly: ThreePaneScaffoldValue,
    owner: PaneStack<*, *>?,
    canPop: Boolean,
    dismiss: () -> Unit,
) {
    val motionScheme = MaterialTheme.motionScheme
    var exit by remember(owner) { mutableStateOf<PaneExit>(PaneExit.Idle) }
    if (owner != null && (!canPop || exit == PaneExit.Committed)) {
        DisposableEffect(owner) {
            // The secondary child takes precedence over the root. Closing it outranks a page pop.
            val callback = BackCallback(
                priority = BackCallback.PRIORITY_MAX,
                onBackProgressed = { if (exit != PaneExit.Committed) exit = PaneExit.Seeking(it.progress) },
                onBackCancelled = { if (exit != PaneExit.Committed) exit = PaneExit.Idle },
                onBack = { exit = PaneExit.Committed },
            )
            owner.backHandler.register(callback)
            onDispose { owner.backHandler.unregister(callback) }
        }
    }
    LaunchedEffect(owner, visible, exit) {
        when (val motion = exit) {
            PaneExit.Idle -> {
                if (scaffold.isPredictiveBackInProgress) {
                    // Retargeting changes Material's pane motion. Rewind the same transition first.
                    coroutineScope {
                        animate(scaffold.progressFraction, 0f, animationSpec = motionScheme.defaultSpatialSpec()) { fraction, _ ->
                            launch { scaffold.seekTo(fraction.coerceIn(0f, 1f), isPredictiveBackInProgress = true) }
                        }
                    }
                    scaffold.snapTo(scaffold.currentState)
                }
                scaffold.animateTo(visible)
            }
            is PaneExit.Seeking -> scaffold.seekTo(motion.fraction, primaryOnly, isPredictiveBackInProgress = true)
            PaneExit.Committed -> {
                // AnimatedPane draws the live content through exit. Decompose then destroys the slot.
                scaffold.animateTo(primaryOnly)
                dismiss()
            }
        }
    }
}

@Composable
private fun ShellFrame(layout: ShellLayout, navigation: @Composable (Boolean, Boolean, WindowInsets) -> Unit, panes: @Composable RowScope.() -> Unit) {
    val railSide = if (layout.railAtStart) WindowInsetsSides.Start else WindowInsetsSides.End
    val safeDrawing = WindowInsets.safeDrawing
    val chromeInsets = if (layout.rail) {
        safeDrawing.only(WindowInsetsSides.Vertical + railSide)
    } else {
        safeDrawing.only(WindowInsetsSides.Horizontal + WindowInsetsSides.Bottom)
    }
    val occupiedInsets = safeDrawing.only(if (layout.rail) railSide else WindowInsetsSides.Bottom)
    Column(Modifier.fillMaxSize()) {
        Row(Modifier.weight(1f)) {
            if (layout.rail && layout.railAtStart) navigation(true, layout.wide, chromeInsets)
            Box(Modifier.weight(1f).consumeWindowInsets(occupiedInsets)) {
                Row(content = panes)
            }
            if (layout.rail && !layout.railAtStart) navigation(true, layout.wide, chromeInsets)
        }
        if (!layout.rail) navigation(false, layout.wide, chromeInsets)
    }
}

@OptIn(ExperimentalDecomposeApi::class)
@Composable
private fun <R : Any, T : Any> PageStack(owner: PaneStack<R, T>, stack: ChildStack<R, T>, content: @Composable (T) -> Unit) {
    val motion = MaterialTheme.motionScheme
    Children(
        stack = stack,
        modifier = Modifier.fillMaxSize(),
        animation = remember(owner, motion) {
            val animator = fade(motion.defaultEffectsSpec()) + scale(motion.defaultSpatialSpec())
            val pageAnimation = stackAnimation<R, T>(animator, disableInputDuringAnimation = true)
            predictiveBackAnimation(owner.backHandler, pageAnimation, onBack = { owner.navigation.pop() })
        },
    ) { child ->
        content(child.instance)
    }
}
