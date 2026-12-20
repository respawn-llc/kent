package sh.kent.mobile

import androidx.compose.ui.window.ComposeUIViewController
import platform.UIKit.UIViewController

fun AppViewController(): UIViewController {
    val graph = createAppGraph()
    return ComposeUIViewController { App(graph) }
}
