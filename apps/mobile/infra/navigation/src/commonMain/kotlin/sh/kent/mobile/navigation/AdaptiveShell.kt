package sh.kent.mobile.navigation

import androidx.compose.animation.AnimatedContent
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.BoxWithConstraintsScope
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.width
import androidx.compose.runtime.Composable
import androidx.compose.runtime.SideEffect
import androidx.compose.runtime.getValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.unit.dp
import com.arkivanov.decompose.extensions.compose.subscribeAsState

data class ShellRegion(val left: Float, val top: Float, val right: Float, val bottom: Float)

data class WindowFacts(
    val left: Float = 0f,
    val top: Float = 0f,
    val right: Float = 0f,
    val bottom: Float = 0f,
    val division: ShellRegion? = null,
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
        val both = layout.wide && detail != null && navigator.eligible(detail.configuration)
        val main = if (both) first.active.instance else detail?.instance ?: first.active.instance
        Column(regionPadding(space)) {
            Row(Modifier.weight(1f).fillMaxWidth()) {
                if (layout.rail && hinge == null) Box(Modifier.width(RailWidth)) { navigation(true) }
                val width = hinge?.let { Modifier.width((it.left - space.left).dp) } ?: Modifier.weight(1f)
                Box(width.fillMaxHeight()) { Pane(main, facts.reducedMotion, content) }
                if (hinge != null) Spacer(Modifier.width((hinge.right - hinge.left).dp))
                if (hinge != null || both) {
                    Box(Modifier.weight(1f).fillMaxHeight()) {
                        detail?.takeIf { both }?.let { Pane(it.instance, facts.reducedMotion, content) }
                    }
                }
                if (hinge != null) Box(Modifier.width(RailWidth)) { navigation(true) }
            }
            if (!layout.rail) navigation(false)
        }
    }
}

@Composable
private fun <T : Any> Pane(entry: T, reducedMotion: Boolean, content: @Composable (T) -> Unit) {
    if (reducedMotion) content(entry) else AnimatedContent(entry) { content(it) }
}
