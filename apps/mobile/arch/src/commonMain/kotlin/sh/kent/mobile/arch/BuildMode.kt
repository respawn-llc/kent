package sh.kent.mobile.arch

import pro.respawn.flowmvi.api.MVIAction
import pro.respawn.flowmvi.api.MVIIntent
import pro.respawn.flowmvi.api.MVIState
import pro.respawn.flowmvi.debugger.plugin.enableRemoteDebugging
import pro.respawn.flowmvi.dsl.StoreBuilder
import pro.respawn.flowmvi.plugins.enableLogging

sealed class BuildMode(val debuggable: Boolean) {
    internal abstract fun <S : MVIState, I : MVIIntent, A : MVIAction> configureDiagnostics(builder: StoreBuilder<S, I, A>)

    data object Debug : BuildMode(true) {
        override fun <S : MVIState, I : MVIIntent, A : MVIAction> configureDiagnostics(builder: StoreBuilder<S, I, A>) {
            builder.enableLogging()
            builder.enableRemoteDebugging()
        }
    }

    data object Release : BuildMode(false) {
        override fun <S : MVIState, I : MVIIntent, A : MVIAction> configureDiagnostics(builder: StoreBuilder<S, I, A>) = Unit
    }
}
