package sh.kent.mobile.arch

import pro.respawn.flowmvi.api.MVIAction
import pro.respawn.flowmvi.api.MVIIntent
import pro.respawn.flowmvi.api.MVIState
import pro.respawn.flowmvi.debugger.plugin.enableRemoteDebugging
import pro.respawn.flowmvi.dsl.StoreBuilder
import pro.respawn.flowmvi.dsl.plugin
import pro.respawn.flowmvi.logging.loge
import pro.respawn.flowmvi.plugins.enableLogging

expect sealed class BuildFlags {
    abstract val isDebug: Boolean

    internal abstract fun <S : MVIState, I : MVIIntent, A : MVIAction> configureDiagnostics(builder: StoreBuilder<S, I, A>)
}

internal fun <S : MVIState, I : MVIIntent, A : MVIAction> StoreBuilder<S, I, A>.enableDebugDiagnostics() {
    enableLogging()
    enableRemoteDebugging()
}

internal fun <S : MVIState, I : MVIIntent, A : MVIAction> StoreBuilder<S, I, A>.enableReleaseDiagnostics() = install(
    plugin {
        onException { exception -> exception.also { loge(it) } }
    },
)
