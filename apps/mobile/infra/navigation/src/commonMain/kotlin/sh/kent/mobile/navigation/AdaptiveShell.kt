package sh.kent.mobile.navigation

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
import androidx.compose.foundation.layout.windowInsetsPadding
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.adaptive.ExperimentalMaterial3AdaptiveApi
import androidx.compose.material3.adaptive.layout.AnimatedPane
import androidx.compose.material3.adaptive.layout.ListDetailPaneScaffold
import androidx.compose.material3.adaptive.layout.ListDetailPaneScaffoldDefaults
import androidx.compose.material3.adaptive.layout.ListDetailPaneScaffoldRole
import androidx.compose.material3.adaptive.layout.ThreePaneScaffoldDestinationItem
import androidx.compose.material3.adaptive.layout.calculateThreePaneScaffoldValue
import androidx.compose.runtime.Composable
import androidx.compose.runtime.SideEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.drawWithContent
import androidx.compose.ui.graphics.layer.drawLayer
import androidx.compose.ui.graphics.rememberGraphicsLayer
import androidx.compose.ui.layout.onSizeChanged
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.unit.Dp
import com.arkivanov.decompose.ExperimentalDecomposeApi
import com.arkivanov.decompose.extensions.compose.stack.Children
import com.arkivanov.decompose.extensions.compose.stack.animation.fade
import com.arkivanov.decompose.extensions.compose.stack.animation.predictiveback.predictiveBackAnimation
import com.arkivanov.decompose.extensions.compose.stack.animation.stackAnimation
import com.arkivanov.decompose.extensions.compose.subscribeAsState
import com.arkivanov.decompose.router.stack.ChildStack
import com.arkivanov.decompose.router.stack.pop
import com.arkivanov.essenty.backhandler.BackCallback
import com.arkivanov.essenty.backhandler.BackHandler

@OptIn(ExperimentalMaterial3AdaptiveApi::class)
@Composable
fun <R : Any, T : Any> AdaptiveShell(
    navigator: AdaptiveNavigator<R, T>,
    navigation: @Composable (rail: Boolean, wide: Boolean, insets: WindowInsets) -> Unit,
    back: @Composable (() -> Unit) -> Unit,
    modal: @Composable (Dp) -> Unit = {},
    content: @Composable (T) -> Unit,
) {
    val window = shellLayout()
    val first by navigator.primary.children.subscribeAsState()
    val slot by navigator.secondary.subscribeAsState()
    val secondary = slot.child?.instance
    val second = secondary?.children?.subscribeAsState()?.value
    val split = navigator.showsSideBySide(window.wide, first.active.configuration, second?.active?.configuration)
    val goBack = { navigator.goBack(split) }
    val activePane = if (second == null) ListDetailPaneScaffoldRole.List else ListDetailPaneScaffoldRole.Detail
    val value = calculateThreePaneScaffoldValue(
        maxHorizontalPartitions = if (split) 2 else 1,
        adaptStrategies = ListDetailPaneScaffoldDefaults.adaptStrategies(),
        currentDestination = ThreePaneScaffoldDestinationItem(activePane, Unit),
    )
    var detailWidth by remember(secondary, split) { mutableStateOf<Dp?>(null) }
    val density = LocalDensity.current
    BoxWithConstraints(Modifier.fillMaxSize()) {
        ShellFrame(window, navigation) {
            ListDetailPaneScaffold(
                directive = if (split) window.directive else window.directive.copy(maxHorizontalPartitions = 1, excludedBounds = emptyList()),
                value = value,
                modifier = Modifier.weight(1f),
                listPane = {
                    AnimatedPane(if (window.equalWidths && split) Modifier.preferredWidth(0.5f) else Modifier) {
                        PageStack(
                            owner = navigator.primary,
                            stack = first,
                            predictive = second == null,
                            showBack = { second == null && it !== first.items.first().instance },
                            back = { back(goBack) },
                            content = content,
                        )
                    }
                },
                detailPane = {
                    AnimatedPane(if (window.equalWidths && split) Modifier.preferredWidth(0.5f) else Modifier) {
                        DetailStack(
                            owner = secondary,
                            stack = second,
                            split = split,
                            onWidthChanged = { detailWidth = with(density) { it.toDp() } },
                            back = { back(goBack) },
                            content = content,
                        )
                    }
                },
            )
        }
        modal(
            if (window.wide) minOf(maxWidth, detailWidth ?: window.directive.defaultPanePreferredWidth) else maxWidth,
        )
    }
}

@Composable
private fun <R : Any, T : Any> DetailStack(
    owner: PaneStack<R, T>?,
    stack: ChildStack<R, T>?,
    split: Boolean,
    onWidthChanged: (Int) -> Unit,
    back: @Composable () -> Unit,
    content: @Composable (T) -> Unit,
) {
    val frame = rememberGraphicsLayer()
    Box(
        Modifier.fillMaxSize().drawWithContent {
            if (stack != null) frame.record { this@drawWithContent.drawContent() }
            drawLayer(frame)
        },
    ) {
        if (owner != null && stack != null) {
            key(owner) {
                Box(if (split) Modifier.onSizeChanged { onWidthChanged(it.width) } else Modifier) {
                    // The slot handles compact Back. A displayed wide stack can pop before the slot dismisses.
                    PageStack(owner = owner, stack = stack, predictive = split, showBack = { true }, back = back, content = content)
                }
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
private fun <R : Any, T : Any> PageStack(
    owner: PaneStack<R, T>,
    stack: ChildStack<R, T>,
    predictive: Boolean,
    showBack: (T) -> Boolean,
    back: @Composable () -> Unit,
    content: @Composable (T) -> Unit,
) {
    val motion = MaterialTheme.motionScheme
    val handler = remember(owner) { PaneBackHandler(owner.backHandler, predictive) }
    SideEffect { handler.setDisplayed(predictive) }
    Children(
        stack = stack,
        modifier = Modifier.fillMaxSize(),
        animation = remember(owner, motion, handler) {
            val pageAnimation = stackAnimation<R, T>(fade(motion.defaultEffectsSpec()), disableInputDuringAnimation = true)
            predictiveBackAnimation(handler, pageAnimation, onBack = { owner.navigation.pop() })
        },
    ) { child ->
        Column(Modifier.fillMaxSize()) {
            val hasBack = showBack(child.instance)
            val safeDrawing = WindowInsets.safeDrawing
            if (hasBack) {
                Box(Modifier.windowInsetsPadding(safeDrawing.only(WindowInsetsSides.Top + WindowInsetsSides.Horizontal))) {
                    back()
                }
            }
            val top = if (hasBack) Modifier.consumeWindowInsets(safeDrawing.only(WindowInsetsSides.Top)) else Modifier
            Box(Modifier.weight(1f).then(top)) {
                content(child.instance)
            }
        }
    }
}

// Keep the stack renderer and its saveable state mounted while the active Back target changes.
private class PaneBackHandler(private val parent: BackHandler, private var displayed: Boolean) : BackHandler {
    private val callbacks = mutableSetOf<BackCallback>()

    override fun isRegistered(callback: BackCallback): Boolean = callback in callbacks

    override fun register(callback: BackCallback) {
        check(callbacks.add(callback))
        if (displayed) parent.register(callback)
    }

    override fun unregister(callback: BackCallback) {
        check(callbacks.remove(callback))
        if (displayed) parent.unregister(callback)
    }

    fun setDisplayed(displayed: Boolean) {
        if (this.displayed == displayed) return
        this.displayed = displayed
        callbacks.forEach { if (displayed) parent.register(it) else parent.unregister(it) }
    }
}
