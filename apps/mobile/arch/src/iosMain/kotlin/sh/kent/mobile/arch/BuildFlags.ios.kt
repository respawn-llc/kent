package sh.kent.mobile.arch

import pro.respawn.flowmvi.api.MVIAction
import pro.respawn.flowmvi.api.MVIIntent
import pro.respawn.flowmvi.api.MVIState
import pro.respawn.flowmvi.dsl.StoreBuilder
import kotlin.experimental.ExperimentalNativeApi
import kotlin.native.Platform

actual sealed class BuildFlags {
    actual abstract val isDebug: Boolean

    internal actual abstract fun <S : MVIState, I : MVIIntent, A : MVIAction> configureDiagnostics(builder: StoreBuilder<S, I, A>)

    data object Current : BuildFlags() {
        @OptIn(ExperimentalNativeApi::class)
        override val isDebug: Boolean get() = Platform.isDebugBinary

        override fun <S : MVIState, I : MVIIntent, A : MVIAction> configureDiagnostics(builder: StoreBuilder<S, I, A>) {
            if (isDebug) {
                builder.enableDebugDiagnostics()
            } else {
                builder.enableReleaseDiagnostics()
            }
        }
    }
}
