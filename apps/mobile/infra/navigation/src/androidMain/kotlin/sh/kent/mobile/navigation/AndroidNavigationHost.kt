package sh.kent.mobile.navigation

import androidx.activity.ComponentActivity
import com.arkivanov.decompose.retainedComponent

fun <T> ComponentActivity.retainedNavigation(factory: (NavigationComponent) -> T): T =
    retainedComponent { factory(NavigationComponent(it)) }
