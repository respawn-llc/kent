package sh.kent.mobile.arch

import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.channels.BufferOverflow
import pro.respawn.flowmvi.annotation.ExperimentalFlowMVIAPI
import pro.respawn.flowmvi.api.ActionShareBehavior
import pro.respawn.flowmvi.api.MVIAction
import pro.respawn.flowmvi.api.MVIIntent
import pro.respawn.flowmvi.api.MVIState
import pro.respawn.flowmvi.dsl.StoreBuilder
import pro.respawn.flowmvi.savedstate.api.SaveBehavior
import pro.respawn.flowmvi.savedstate.api.Saver
import pro.respawn.flowmvi.savedstate.plugins.saveStatePlugin

class StoreConfiguration(private val mode: BuildMode, private val background: CoroutineDispatcher = Dispatchers.Default) {
    @OptIn(ExperimentalFlowMVIAPI::class)
    operator fun <S : MVIState, I : MVIIntent, A : MVIAction> StoreBuilder<S, I, A>.invoke(name: String, saver: Saver<S>? = null) {
        configure {
            this.name = name
            debuggable = mode.debuggable
            actionShareBehavior = ActionShareBehavior.Distribute()
            onOverflow = BufferOverflow.SUSPEND
            parallelIntents = true
            allowIdleSubscriptions = true
        }
        mode.configureDiagnostics(this)
        if (saver != null) {
            install(
                saveStatePlugin(
                    saver = saver,
                    context = background,
                    behaviors = setOf(SaveBehavior.Periodic(), SaveBehavior.OnUnsubscribe()),
                    resetOnException = false,
                ),
            )
        }
    }
}
