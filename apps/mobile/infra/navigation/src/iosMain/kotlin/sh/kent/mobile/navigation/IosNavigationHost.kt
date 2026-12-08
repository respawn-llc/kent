package sh.kent.mobile.navigation

import com.arkivanov.decompose.DefaultComponentContext
import com.arkivanov.essenty.lifecycle.ApplicationLifecycle

fun applicationNavigationContext(): NavigationComponent =
    NavigationComponent(DefaultComponentContext(ApplicationLifecycle()))
