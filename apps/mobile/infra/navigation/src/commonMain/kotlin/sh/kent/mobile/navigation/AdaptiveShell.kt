package sh.kent.mobile.navigation

import androidx.compose.animation.AnimatedContent
import androidx.compose.animation.core.Transition
import androidx.compose.animation.core.createChildTransition
import androidx.compose.animation.core.updateTransition
import androidx.compose.animation.fadeIn
import androidx.compose.animation.fadeOut
import androidx.compose.animation.togetherWith
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.BoxWithConstraintsScope
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.RowScope
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.width
import androidx.compose.material3.MaterialTheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.SideEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.ui.Modifier
import androidx.compose.ui.input.key.onPreviewKeyEvent
import androidx.compose.ui.input.pointer.PointerEventPass
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.platform.LocalFocusManager
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import com.arkivanov.decompose.extensions.compose.subscribeAsState

data class ShellRegion(val left: Float, val top: Float, val right: Float, val bottom: Float)

data class WindowFacts(
    val left: Float = 0f,
    val top: Float = 0f,
    val right: Float = 0f,
    val bottom: Float = 0f,
    val division: ShellRegion? = null,
    val foldable: Boolean = false,
    val occlusions: List<ShellRegion> = emptyList(),
    val reducedMotion: Boolean = false,
)

private const val RailBreakpoint = 600
private const val PaneBreakpoint = 840
private const val MinFoldPane = 280
private val RailWidth = 80.dp

private fun ShellRegion.intersects(other: ShellRegion) = left < other.right && right > other.left && top < other.bottom && bottom > other.top

private fun ShellRegion.clear(obstruction: ShellRegion): ShellRegion {
    if (!intersects(obstruction)) return this
    return listOf(
        copy(left = obstruction.right),
        copy(right = obstruction.left),
        copy(top = obstruction.bottom),
        copy(bottom = obstruction.top),
    ).maxBy { (it.right - it.left).coerceAtLeast(0f) * (it.bottom - it.top).coerceAtLeast(0f) }
}

private data class Layout(val space: ShellRegion, val hinge: ShellRegion?) {
    val rail = hinge != null || space.right - space.left >= RailBreakpoint
    val wide = hinge?.let { minOf(it.left - space.left, space.right - it.right - RailWidth.value) >= MinFoldPane }
        ?: (space.right - space.left >= PaneBreakpoint)
}

private fun WindowFacts.layout(width: Float, height: Float): Layout {
    val space = occlusions.fold(ShellRegion(left, top, width - right, height - bottom), ShellRegion::clear)
    return Layout(space, division?.takeIf { space.intersects(it) && it.left > space.left && it.right < space.right })
}

@Composable
private fun Layout.secondaryWidth(): Dp = when {
    hinge != null -> (space.right - hinge.right).dp - RailWidth
    else -> ((space.right - space.left).dp - RailWidth) / 2
}

@Composable
private fun BoxWithConstraintsScope.regionPadding(space: ShellRegion) = Modifier.fillMaxSize().padding(
    start = space.left.dp,
    top = space.top.dp,
    end = maxWidth - space.right.dp,
    bottom = maxHeight - space.bottom.dp,
)

@Composable
fun <R : Any, T : Any> AdaptiveShell(
    navigator: AdaptiveNavigator<R, T>,
    facts: WindowFacts,
    navigation: @Composable (rail: Boolean) -> Unit,
    back: @Composable (() -> Unit) -> Unit,
    content: @Composable (T) -> Unit,
) {
    val first by navigator.primary.children.subscribeAsState()
    val slot by navigator.secondary.subscribeAsState()
    val secondary = slot.child?.instance
    val second = secondary?.children?.subscribeAsState()?.value
    BoxWithConstraints(Modifier.fillMaxSize()) {
        val layout = facts.layout(maxWidth.value, maxHeight.value)
        val (space, hinge) = layout
        val panes = remember(first, second, layout.wide, navigator) { navigator.presentation(layout.wide) }
        val transition = if (facts.reducedMotion) null else updateTransition(panes)
        val blocked = transition != null && (transition.currentState != transition.targetState || transition.isRunning)
        val focus = LocalFocusManager.current
        SideEffect {
            navigator.present(layout.wide, blocked)
            if (blocked) focus.clearFocus(force = true)
        }
        val railRight = hinge != null || facts.foldable
        Frame(layout.rail, railRight, navigation, regionPadding(space).navigationInput(blocked)) {
            Column(Modifier.weight(1f).fillMaxHeight()) {
                if (panes.mainBack) back(navigator::goBack)
                Pane(panes.main, transition?.createChildTransition { it.main }) { entry ->
                    if (entry !== panes.side) content(entry)
                }
            }
            SidePane(panes.side, layout, transition?.createChildTransition { it.side }) { child ->
                if (child !== panes.main) {
                    back(navigator::goBack)
                    content(child)
                }
            }
        }
    }
}

@Composable
private fun Modifier.navigationInput(blocked: Boolean): Modifier {
    val blockPointers by rememberUpdatedState(blocked)
    return onPreviewKeyEvent { blocked }.pointerInput(Unit) {
        awaitPointerEventScope {
            while (true) {
                val event = awaitPointerEvent(PointerEventPass.Initial)
                if (blockPointers) event.changes.forEach { it.consume() }
            }
        }
    }
}

@Composable
private fun <T : Any> SidePane(entry: T?, layout: Layout, transition: Transition<T?>?, content: @Composable (T) -> Unit) {
    val body: @Composable (T?) -> Unit = { child ->
        if (child != null) {
            Row {
                layout.hinge?.let { Spacer(Modifier.width((it.right - it.left).dp)) }
                Column(Modifier.width(layout.secondaryWidth()).fillMaxHeight()) { content(child) }
            }
        }
    }
    val effects = MaterialTheme.motionScheme.defaultEffectsSpec<Float>()
    if (transition == null) {
        body(entry)
    } else {
        transition.AnimatedContent(
            transitionSpec = {
                val fade = fadeIn(effects) togetherWith fadeOut(effects)
                if (layout.hinge != null) fade.using(null) else fade
            },
        ) { body(it) }
    }
}

@Composable
private fun Frame(
    rail: Boolean,
    railRight: Boolean,
    navigation: @Composable (Boolean) -> Unit,
    modifier: Modifier = Modifier,
    panes: @Composable RowScope.() -> Unit,
) {
    Column(modifier) {
        Row(Modifier.weight(1f).fillMaxWidth()) {
            if (rail && !railRight) Box(Modifier.width(RailWidth)) { navigation(true) }
            panes()
            if (rail && railRight) Box(Modifier.width(RailWidth)) { navigation(true) }
        }
        if (!rail) navigation(false)
    }
}

@Composable
private fun <T : Any> Pane(entry: T, transition: Transition<T>?, content: @Composable (T) -> Unit) {
    val effects = MaterialTheme.motionScheme.defaultEffectsSpec<Float>()
    if (transition == null) content(entry) else transition.AnimatedContent(transitionSpec = { fadeIn(effects) togetherWith fadeOut(effects) }) { content(it) }
}
