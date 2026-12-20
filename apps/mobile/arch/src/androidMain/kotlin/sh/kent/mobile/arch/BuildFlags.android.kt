package sh.kent.mobile.arch

import pro.respawn.flowmvi.api.MVIAction
import pro.respawn.flowmvi.api.MVIIntent
import pro.respawn.flowmvi.api.MVIState
import pro.respawn.flowmvi.dsl.StoreBuilder

actual sealed class BuildFlags {
    actual abstract val isDebug: Boolean

    internal actual abstract fun <S : MVIState, I : MVIIntent, A : MVIAction> configureDiagnostics(builder: StoreBuilder<S, I, A>)

    // The app selects a singleton with its build-time constant, so R8 can remove this object and its plugins from Release.
    data object Debug : BuildFlags() {
        override val isDebug: Boolean get() = true

        override fun <S : MVIState, I : MVIIntent, A : MVIAction> configureDiagnostics(builder: StoreBuilder<S, I, A>) = builder.enableDebugDiagnostics()
    }

    data object Release : BuildFlags() {
        override val isDebug: Boolean get() = false

        override fun <S : MVIState, I : MVIIntent, A : MVIAction> configureDiagnostics(builder: StoreBuilder<S, I, A>) = builder.enableReleaseDiagnostics()
    }
}
