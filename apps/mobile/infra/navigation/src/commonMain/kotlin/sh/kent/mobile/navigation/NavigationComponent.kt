package sh.kent.mobile.navigation

import androidx.compose.runtime.Composable
import com.arkivanov.decompose.ComponentContext
import pro.respawn.flowmvi.compose.dsl.ProvideSubscriberLifecycle
import pro.respawn.flowmvi.essenty.dsl.retainedScope
import pro.respawn.flowmvi.essenty.lifecycle.asSubscriberLifecycle

class NavigationComponent(context: ComponentContext) : ComponentContext by context {
    val scope = instanceKeeper.retainedScope()
    private val subscriberLifecycle = lifecycle.asSubscriberLifecycle

    @Composable
    fun Content(content: @Composable () -> Unit) {
        ProvideSubscriberLifecycle(subscriberLifecycle, content)
    }
}
