package sh.kent.mobile.arch

import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.IO
import kotlinx.coroutines.channels.BufferOverflow
import pro.respawn.flowmvi.annotation.ExperimentalFlowMVIAPI
import pro.respawn.flowmvi.api.MVIAction
import pro.respawn.flowmvi.api.MVIIntent
import pro.respawn.flowmvi.api.MVIState
import pro.respawn.flowmvi.debugger.plugin.enableRemoteDebugging
import pro.respawn.flowmvi.dsl.StoreBuilder
import pro.respawn.flowmvi.plugins.enableLogging
import pro.respawn.flowmvi.savedstate.api.Saver
import pro.respawn.flowmvi.savedstate.plugins.saveStatePlugin

@OptIn(ExperimentalFlowMVIAPI::class)
fun <S : MVIState, I : MVIIntent, A : MVIAction> StoreBuilder<S, I, A>.configure(
    flags: BuildFlags,
    name: String,
    saver: Saver<S>? = null,
    worker: CoroutineDispatcher = Dispatchers.IO,
) {
    configure {
        this.name = name
        debuggable = flags.isDebug
        onOverflow = BufferOverflow.SUSPEND
        parallelIntents = true
        allowIdleSubscriptions = true
    }
    if (flags.isDebug) {
        enableLogging()
        enableRemoteDebugging()
    }
    if (saver != null) install(saveStatePlugin(saver, context = worker))
}
