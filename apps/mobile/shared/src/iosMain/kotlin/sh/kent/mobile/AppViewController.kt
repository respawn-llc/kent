package sh.kent.mobile

import androidx.compose.ui.window.ComposeUIViewController
import androidx.compose.runtime.CompositionLocalProvider
import platform.UIKit.UIViewController

fun AppViewController(graph: AppGraph, system24Hour: () -> Boolean): UIViewController {
    return ComposeUIViewController {
        CompositionLocalProvider(LocalSystem24Hour provides system24Hour) { App(graph) }
    }
}
