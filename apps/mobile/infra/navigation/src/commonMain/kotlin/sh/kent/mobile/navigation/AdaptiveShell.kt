package sh.kent.mobile.navigation

import androidx.compose.animation.AnimatedContent
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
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

@Composable
fun <R : Any, T : Any> AdaptiveShell(
    navigator: AdaptiveNavigator<R, T>,
    facts: WindowFacts,
    navigation: @Composable (rail: Boolean) -> Unit,
    content: @Composable (T) -> Unit,
) {
    val first by navigator.primary.children.subscribeAsState()
    val slot by navigator.secondary.subscribeAsState()
    val second = slot.child?.instance?.children?.subscribeAsState()?.value
    BoxWithConstraints(Modifier.fillMaxSize()) {
        val bottomEdge = maxHeight.value - facts.bottom
        val rightEdge = maxWidth.value - facts.right
        // The top system area can extend into otherwise usable space on foldables.
        val active = facts.occlusions.filter { it.left < rightEdge && it.right > facts.left && it.top < bottomEdge && it.bottom > facts.top }
        val topInset = maxOf(facts.top, active.maxOfOrNull { it.bottom } ?: facts.top)
        val usable = rightEdge - facts.left
        val hinge = facts.division?.takeIf { it.left > facts.left && it.right < rightEdge && it.bottom > topInset && it.top < bottomEdge }
        val rail = hinge != null || usable >= 600
        val railWidth = if (rail) 80.dp else 0.dp
        val twoPanes = hinge?.let { minOf(it.left - facts.left, rightEdge - it.right - railWidth.value) >= 280 } ?: (usable >= 840)
        SideEffect { navigator.present(twoPanes) }
        val both = twoPanes && second != null && navigator.eligible(second.active.configuration)
        Column(Modifier.fillMaxSize().padding(start = facts.left.dp, top = topInset.dp, end = facts.right.dp, bottom = facts.bottom.dp)) {
            Row(Modifier.weight(1f).fillMaxWidth()) {
                if (rail && hinge == null) Box(Modifier.width(railWidth)) { navigation(true) }
                if (hinge != null) {
                    Box(Modifier.width((hinge.left - facts.left).dp).fillMaxHeight()) {
                        val page = if (second != null && !both) second.active.instance else first.active.instance
                        Pane(page, facts.reducedMotion, content)
                    }
                    Spacer(Modifier.width((hinge.right - hinge.left).dp))
                    Box(Modifier.weight(1f).fillMaxHeight()) {
                        if (both && second != null) Pane(second.active.instance, facts.reducedMotion, content)
                    }
                    Box(Modifier.width(railWidth)) { navigation(true) }
                } else {
                    Box(Modifier.weight(1f).fillMaxHeight()) {
                        Pane(if (both) first.active.instance else second?.active?.instance ?: first.active.instance, facts.reducedMotion, content)
                    }
                    if (both && second != null) Box(Modifier.weight(1f).fillMaxHeight()) { Pane(second.active.instance, facts.reducedMotion, content) }
                }
            }
            if (!rail) navigation(false)
        }
    }
}

@Composable
private fun <T : Any> Pane(entry: T, reducedMotion: Boolean, content: @Composable (T) -> Unit) {
    if (reducedMotion) content(entry) else AnimatedContent(entry) { content(it) }
}
