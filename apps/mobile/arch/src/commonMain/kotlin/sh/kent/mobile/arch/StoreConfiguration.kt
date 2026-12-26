package sh.kent.mobile.arch

import kotlinx.coroutines.channels.BufferOverflow
import pro.respawn.flowmvi.annotation.ExperimentalFlowMVIAPI
import pro.respawn.flowmvi.api.ActionShareBehavior
import pro.respawn.flowmvi.api.MVIAction
import pro.respawn.flowmvi.api.MVIIntent
import pro.respawn.flowmvi.api.MVIState
import pro.respawn.flowmvi.debugger.plugin.enableRemoteDebugging
import pro.respawn.flowmvi.dsl.StoreBuilder
import pro.respawn.flowmvi.dsl.plugin
import pro.respawn.flowmvi.logging.loge
import pro.respawn.flowmvi.plugins.enableLogging

class StoreConfiguration(private val buildFlags: BuildFlags) {
    @OptIn(ExperimentalFlowMVIAPI::class)
    internal operator fun <S : MVIState, I : MVIIntent, A : MVIAction> StoreBuilder<S, I, A>.invoke(name: String) {
        configure {
            this.name = name
            debuggable = buildFlags.isDebug
            actionShareBehavior = ActionShareBehavior.Distribute()
            onOverflow = BufferOverflow.SUSPEND
            parallelIntents = true
            allowIdleSubscriptions = true
        }
        if (buildFlags.isDebug) {
            enableLogging()
            enableRemoteDebugging()
        } else {
            install(
                plugin {
                    onException { exception -> exception.also { loge(it) } }
                },
            )
        }
    }
}

fun <S : MVIState, I : MVIIntent, A : MVIAction> StoreBuilder<S, I, A>.configure(configuration: StoreConfiguration, name: String) =
    with(configuration) { invoke(name = name) }
