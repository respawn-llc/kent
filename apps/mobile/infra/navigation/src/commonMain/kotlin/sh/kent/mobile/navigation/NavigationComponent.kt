package sh.kent.mobile.navigation

import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.remember
import androidx.compose.runtime.staticCompositionLocalOf
import com.arkivanov.decompose.ComponentContext
import com.arkivanov.essenty.instancekeeper.InstanceKeeper
import com.arkivanov.essenty.instancekeeper.getOrCreate
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.MainScope
import kotlinx.coroutines.cancel
import pro.respawn.flowmvi.compose.dsl.ProvideSubscriberLifecycle
import pro.respawn.flowmvi.essenty.lifecycle.asSubscriberLifecycle

class NavigationComponent(context: ComponentContext) : ComponentContext by context {
    fun <T> container(factory: (CoroutineScope) -> T): T =
        instanceKeeper.getOrCreate(key = Entry::class) { Entry(factory) }.container

    fun <T, A> container(factory: (CoroutineScope, A) -> T, arguments: A): T =
        container { scope -> factory(scope, arguments) }

    private class Entry<T>(create: (CoroutineScope) -> T) : InstanceKeeper.Instance {
        private val scope = MainScope()
        val container = create(scope)
        override fun onDestroy() = scope.cancel()
    }
}

val LocalComponent = staticCompositionLocalOf<NavigationComponent> { error("Missing navigation component") }

@Composable
fun NavigationComponent.Content(content: @Composable () -> Unit) {
    CompositionLocalProvider(LocalComponent provides this) {
        ProvideSubscriberLifecycle(remember(lifecycle) { lifecycle.asSubscriberLifecycle }, content)
    }
}
