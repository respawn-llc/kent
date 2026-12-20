package sh.kent.mobile

import androidx.compose.runtime.staticCompositionLocalOf
import dev.zacsweers.metro.DependencyGraph
import dev.zacsweers.metro.createGraph

@DependencyGraph
interface AppGraph

internal val LocalAppGraph = staticCompositionLocalOf<AppGraph> { error("App graph was not provided") }

fun createAppGraph(): AppGraph = createGraph<AppGraph>()
