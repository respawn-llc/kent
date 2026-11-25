package sh.kent.mobile

import androidx.compose.ui.window.ComposeUIViewController
import platform.UIKit.UIViewController

fun KentViewController(): UIViewController {
    val root = startKent()
    return ComposeUIViewController { root.Content() }
}
