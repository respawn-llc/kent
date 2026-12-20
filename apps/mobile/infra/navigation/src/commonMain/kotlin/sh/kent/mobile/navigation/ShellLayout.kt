package sh.kent.mobile.navigation

import androidx.compose.material3.adaptive.ExperimentalMaterial3AdaptiveApi
import androidx.compose.material3.adaptive.layout.PaneScaffoldDirective
import androidx.compose.runtime.Composable

@OptIn(ExperimentalMaterial3AdaptiveApi::class)
internal data class ShellLayout(val directive: PaneScaffoldDirective, val rail: Boolean, val railAtStart: Boolean, val equalWidths: Boolean) {
    val wide get() = directive.maxHorizontalPartitions == 2
}

@Composable
internal expect fun shellLayout(): ShellLayout
