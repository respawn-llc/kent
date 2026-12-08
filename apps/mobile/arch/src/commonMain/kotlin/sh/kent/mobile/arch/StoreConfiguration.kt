package sh.kent.mobile.arch

import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.channels.BufferOverflow
import pro.respawn.flowmvi.annotation.ExperimentalFlowMVIAPI
import pro.respawn.flowmvi.api.ActionShareBehavior
import pro.respawn.flowmvi.api.MVIAction
import pro.respawn.flowmvi.api.MVIIntent
import pro.respawn.flowmvi.api.MVIState
import pro.respawn.flowmvi.debugger.plugin.enableRemoteDebugging
import pro.respawn.flowmvi.dsl.StoreBuilder
import pro.respawn.flowmvi.plugins.enableLogging
import pro.respawn.flowmvi.savedstate.api.SaveBehavior
import pro.respawn.flowmvi.savedstate.api.Saver
import pro.respawn.flowmvi.savedstate.plugins.saveStatePlugin

class StoreConfiguration(private val debug: Boolean, private val background: CoroutineDispatcher = Dispatchers.Default) {
    @OptIn(ExperimentalFlowMVIAPI::class)
    operator fun <S : MVIState, I : MVIIntent, A : MVIAction> StoreBuilder<S, I, A>.invoke(name: String, diagnosticsSafe: Boolean, saver: Saver<S>? = null) {
        configure {
            this.name = name
            debuggable = debug
            actionShareBehavior = ActionShareBehavior.Distribute()
            onOverflow = BufferOverflow.SUSPEND
            parallelIntents = true
            allowIdleSubscriptions = true
        }
        if (debug && diagnosticsSafe) {
            enableLogging()
            enableRemoteDebugging()
        }
        if (saver != null) {
            install(saveStatePlugin(saver, background, behaviors = setOf(SaveBehavior.Periodic(), SaveBehavior.OnUnsubscribe())))
        }
    }
}
