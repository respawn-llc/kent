package sh.kent.mobile

import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.compose.ui.window.ComposeUIViewController
import com.arkivanov.decompose.DefaultComponentContext
import com.arkivanov.essenty.lifecycle.LifecycleRegistry
import com.arkivanov.essenty.lifecycle.destroy
import com.arkivanov.essenty.lifecycle.resume
import com.arkivanov.essenty.lifecycle.stop
import platform.UIKit.UIViewController
import sh.kent.mobile.navigation.WindowFacts

class AppWindow(graph: AppGraph, system24Hour: () -> Boolean) {
    private val lifecycle = LifecycleRegistry()
    private val navigation = AppNavigation(DefaultComponentContext(lifecycle), graph)
    var facts by mutableStateOf(WindowFacts())
    val controller: UIViewController = ComposeUIViewController {
        CompositionLocalProvider(LocalSystem24Hour provides system24Hour) {
            App(graph, navigation, facts)
        }
    }

    fun activate() = lifecycle.resume()
    fun deactivate() = lifecycle.stop()
    fun close() = lifecycle.destroy()
}
