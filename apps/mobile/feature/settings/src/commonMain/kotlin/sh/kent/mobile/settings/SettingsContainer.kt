package sh.kent.mobile.settings

import dev.zacsweers.metro.Assisted
import dev.zacsweers.metro.AssistedFactory
import dev.zacsweers.metro.AssistedInject
import kotlinx.coroutines.CoroutineScope
import pro.respawn.apiresult.ApiResult
import pro.respawn.apiresult.flatMap
import pro.respawn.flowmvi.api.Container
import pro.respawn.flowmvi.api.MVIIntent
import pro.respawn.flowmvi.api.MVIState
import pro.respawn.flowmvi.dsl.store
import pro.respawn.flowmvi.plugins.recover
import pro.respawn.flowmvi.plugins.reduce
import sh.kent.mobile.arch.StoreConfiguration
import sh.kent.mobile.domain.AppearanceRepository
import sh.kent.mobile.domain.Brightness
import sh.kent.mobile.domain.ClockFormat
import sh.kent.mobile.domain.ConnectionProbe
import sh.kent.mobile.domain.Endpoint
import sh.kent.mobile.domain.PeerIdentity
import sh.kent.mobile.domain.TransportSecurity

sealed interface TestButton {
    data object Idle : TestButton
    data object Invalid : TestButton
    data object Running : TestButton
    data class Finished(val outcome: ApiResult<PeerIdentity>) : TestButton
}

sealed interface SettingsState : MVIState {
    data class Content(
        val host: String = "",
        val port: String = "",
        val security: TransportSecurity = TransportSecurity.Encrypted,
        val button: TestButton = TestButton.Idle,
    ) : SettingsState
    data class Error(val form: Content, val cause: Throwable) : SettingsState
}

sealed interface SettingsIntent : MVIIntent {
    data object Retry : SettingsIntent
    data class Theme(val value: Brightness) : SettingsIntent
    data class Clock(val value: ClockFormat) : SettingsIntent
    data class DeviceColors(val enabled: Boolean) : SettingsIntent
    sealed interface Edit : SettingsIntent
    data class Host(val text: String) : Edit
    data class Port(val text: String) : Edit
    data class Security(val value: TransportSecurity) : Edit
    data object Test : SettingsIntent
}

@AssistedInject
class SettingsContainer(
    @Assisted scope: CoroutineScope,
    @Assisted probe: ConnectionProbe,
    configuration: StoreConfiguration,
    preferences: AppearanceRepository,
) : Container<SettingsState, SettingsIntent, Nothing> {
    @AssistedFactory
    fun interface Factory {
        fun create(scope: CoroutineScope, probe: ConnectionProbe): SettingsContainer
    }

    override val store = store<SettingsState, SettingsIntent, Nothing>(SettingsState.Content(), scope) {
        with(configuration) { invoke("Settings", diagnosticsSafe = false) }
        recover {
            updateState {
                when (this) {
                    is SettingsState.Content -> SettingsState.Error(this, it)
                    is SettingsState.Error -> copy(cause = it)
                }
            }
            null
        }
        reduce { intent ->
            when (intent) {
                SettingsIntent.Retry -> updateState { if (this is SettingsState.Error) form else this }
                is SettingsIntent.Theme -> preferences.update { it.copy(brightness = intent.value) }
                is SettingsIntent.Clock -> preferences.update { it.copy(clock = intent.value) }
                is SettingsIntent.DeviceColors -> preferences.update { it.copy(deviceColors = intent.enabled) }
                is SettingsIntent.Edit -> updateState {
                    if (this !is SettingsState.Content || button == TestButton.Running) return@updateState this
                    when (intent) {
                        is SettingsIntent.Host -> copy(host = intent.text, button = TestButton.Idle)
                        is SettingsIntent.Port -> copy(port = intent.text, button = TestButton.Idle)
                        is SettingsIntent.Security -> copy(security = intent.value, button = TestButton.Idle)
                    }
                }
                SettingsIntent.Test -> {
                    var admitted: Endpoint? = null
                    updateState {
                        if (this !is SettingsState.Content || button == TestButton.Running) return@updateState this
                        admitted = Endpoint.parse(host, port, security)
                        copy(button = if (admitted == null) TestButton.Invalid else TestButton.Running)
                    }
                    admitted?.let {
                        val result = ApiResult { probe.test(it) }.flatMap { outcome -> outcome }
                        val finished = TestButton.Finished(result)
                        updateState {
                            when (this) {
                                is SettingsState.Content -> copy(button = finished)
                                is SettingsState.Error -> copy(form = form.copy(button = finished))
                            }
                        }
                    }
                }
            }
        }
    }
}
