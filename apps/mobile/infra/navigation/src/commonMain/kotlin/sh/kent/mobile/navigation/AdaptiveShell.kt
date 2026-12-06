package sh.kent.mobile.navigation

import androidx.compose.animation.AnimatedContent
import androidx.compose.animation.core.animateDpAsState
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
import androidx.compose.runtime.key
import androidx.compose.ui.Modifier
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
private fun Layout.secondaryWidth(both: Boolean, reducedMotion: Boolean): Dp {
    val target = when {
        !both -> 0.dp
        hinge != null -> (space.right - hinge.right).dp - RailWidth
        else -> ((space.right - space.left).dp - RailWidth) / 2
    }
    return if (reducedMotion || hinge != null) target else animateDpAsState(target, MaterialTheme.motionScheme.defaultSpatialSpec()).value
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
        SideEffect { navigator.present(layout.wide) }
        val detail = second?.active
        val both = navigator.showsTwoPanes(layout.wide, detail?.configuration)
        val main = if (both) first.active.instance else detail?.instance ?: first.active.instance
        val railRight = hinge != null || facts.foldable
        val width = layout.secondaryWidth(both, facts.reducedMotion)
        Frame(layout.rail, railRight, navigation, regionPadding(space)) {
            Column(Modifier.weight(1f).fillMaxHeight()) {
                if (!both && (detail != null || first.backStack.isNotEmpty())) back(navigator::goBack)
                key(both) { Pane(main, facts.reducedMotion, content) }
            }
            if (hinge != null && both) Spacer(Modifier.width((hinge.right - hinge.left).dp))
            if (width > 0.dp) {
                Column(Modifier.width(width).fillMaxHeight()) {
                    if (both && detail != null) {
                        back(navigator::goBack)
                        Pane(detail.instance, facts.reducedMotion, content)
                    }
                }
            }
        }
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
private fun <T : Any> Pane(entry: T, reducedMotion: Boolean, content: @Composable (T) -> Unit) {
    val effects = MaterialTheme.motionScheme.defaultEffectsSpec<Float>()
    if (reducedMotion) content(entry) else AnimatedContent(entry, transitionSpec = { fadeIn(effects) togetherWith fadeOut(effects) }) { content(it) }
}
