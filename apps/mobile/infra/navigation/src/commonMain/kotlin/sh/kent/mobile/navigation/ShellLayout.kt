package sh.kent.mobile.navigation

import androidx.compose.material3.adaptive.ExperimentalMaterial3AdaptiveApi
import androidx.compose.material3.adaptive.layout.PaneScaffoldDirective
import androidx.compose.runtime.Composable

@OptIn(ExperimentalMaterial3AdaptiveApi::class)
internal data class ShellLayout(val directive: PaneScaffoldDirective, val rail: Boolean, val railAtStart: Boolean, val equalWidths: Boolean) {
    val wide get() = directive.maxHorizontalPartitions == 2

    // Material's copy() turns autofocus back on, opening the keyboard when a swipe is cancelled.
    fun paneDirective(split: Boolean) = with(directive) {
        PaneScaffoldDirective(
            maxHorizontalPartitions = if (split) maxHorizontalPartitions else 1,
            horizontalPartitionSpacerSize = horizontalPartitionSpacerSize,
            maxVerticalPartitions = maxVerticalPartitions,
            verticalPartitionSpacerSize = verticalPartitionSpacerSize,
            defaultPanePreferredWidth = defaultPanePreferredWidth,
            defaultPanePreferredHeight = defaultPanePreferredHeight,
            excludedBounds = if (split) excludedBounds else emptyList(),
            shouldAutoFocusCurrentDestination = false,
        )
    }
}

@Composable
internal expect fun shellLayout(): ShellLayout
