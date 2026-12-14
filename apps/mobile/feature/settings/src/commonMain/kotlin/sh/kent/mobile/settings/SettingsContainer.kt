package sh.kent.mobile.settings

import co.touchlab.kermit.Logger
import dev.zacsweers.metro.Assisted
import dev.zacsweers.metro.AssistedFactory
import dev.zacsweers.metro.AssistedInject
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.launch
import pro.respawn.apiresult.fold
import pro.respawn.flowmvi.api.Container
import pro.respawn.flowmvi.api.MVIIntent
import pro.respawn.flowmvi.api.MVIState
import pro.respawn.flowmvi.dsl.store
import pro.respawn.flowmvi.dsl.updateState
import pro.respawn.flowmvi.dsl.withState
import pro.respawn.flowmvi.plugins.recover
import pro.respawn.flowmvi.plugins.reduce
import pro.respawn.flowmvi.savedstate.api.Saver
import pro.respawn.flowmvi.savedstate.dsl.MapSaver
import sh.kent.mobile.arch.StoreConfiguration
import sh.kent.mobile.domain.AddressDraft
import sh.kent.mobile.domain.Brightness
import sh.kent.mobile.domain.ClockFormat
import sh.kent.mobile.domain.ConnectionFailure
import sh.kent.mobile.domain.ConnectionRepository
import sh.kent.mobile.domain.SettingsManager
import sh.kent.mobile.domain.SettingsStorageFailure
import sh.kent.mobile.domain.UISettings

sealed interface ConnectionStatus {
    data object Idle : ConnectionStatus
    data object Connecting : ConnectionStatus
    data class Connected(val version: String) : ConnectionStatus
    sealed interface Failure : ConnectionStatus {
        data class VersionMismatch(val required: String) : Failure
        data object Unreachable : Failure
        data object InvalidResponse : Failure
        data object ServerRejected : Failure
        data object EncryptionRequired : Failure
    }
}

private fun ConnectionFailure.status(): ConnectionStatus.Failure = when (this) {
    is ConnectionFailure.VersionMismatch -> ConnectionStatus.Failure.VersionMismatch(required)
    is ConnectionFailure.Unreachable -> ConnectionStatus.Failure.Unreachable
    is ConnectionFailure.InvalidResponse -> ConnectionStatus.Failure.InvalidResponse
    is ConnectionFailure.Server -> ConnectionStatus.Failure.ServerRejected
    is ConnectionFailure.EncryptionRequired -> ConnectionStatus.Failure.EncryptionRequired
}

sealed interface SettingsState : MVIState {
    data class Content(val address: AddressEditor = AddressEditor.Accepted(), val connection: ConnectionStatus = ConnectionStatus.Idle) :
        SettingsState {
        val connecting: Boolean get() = connection == ConnectionStatus.Connecting
    }
    data class Error(val address: AddressEditor) : SettingsState
}

sealed interface SettingsIntent : MVIIntent {
    data class ThemeSelected(val value: Brightness) : SettingsIntent
    data class ClockFormatSelected(val value: ClockFormat) : SettingsIntent
    data class DeviceColorsChanged(val enabled: Boolean) : SettingsIntent
    sealed interface AddressEdited : SettingsIntent {
        data class Admitted(val draft: AddressDraft) : AddressEdited
        data object Rejected : AddressEdited
    }
    data object ConnectClicked : SettingsIntent
}

@AssistedInject
class SettingsContainer(
    @Assisted scope: CoroutineScope,
    @Assisted saver: Saver<SettingsCheckpoint>,
    repository: ConnectionRepository,
    configuration: StoreConfiguration,
    preferences: SettingsManager<UISettings>,
) : Container<SettingsState, SettingsIntent, Nothing> {
    @AssistedFactory
    fun interface Factory {
        fun create(scope: CoroutineScope, saver: Saver<SettingsCheckpoint>): SettingsContainer
    }

    override val store = store<SettingsState, SettingsIntent, Nothing>(SettingsState.Content(), scope) {
        val settingsSaver = MapSaver<SettingsState, SettingsCheckpoint>(
            delegate = saver,
            from = SettingsCheckpoint::restore,
            to = { it?.addressEditor?.checkpoint() },
        )
        with(configuration) { invoke(name = "Settings", saver = settingsSaver) }
        recover {
            if (it !is SettingsStorageFailure && config.debuggable) return@recover it
            Logger.e(it) { "Settings action failed" }
            updateState { SettingsState.Error(addressEditor) }
            null
        }
        reduce { intent ->
            when (intent) {
                is SettingsIntent.ThemeSelected -> preferences.update { it.copy(brightness = intent.value) }
                is SettingsIntent.ClockFormatSelected -> preferences.update { it.copy(clock = intent.value) }
                is SettingsIntent.DeviceColorsChanged -> preferences.update { it.copy(deviceColors = intent.enabled) }
                is SettingsIntent.AddressEdited -> updateState<SettingsState.Content, _> {
                    if (connecting) return@updateState this
                    val edited = when (intent) {
                        is SettingsIntent.AddressEdited.Admitted -> {
                            if (intent.draft.text == address.text) return@updateState this
                            AddressEditor.Accepted(intent.draft)
                        }
                        SettingsIntent.AddressEdited.Rejected -> AddressEditor.Rejected(address.draft)
                    }
                    copy(address = edited, connection = ConnectionStatus.Idle)
                }
                SettingsIntent.ConnectClicked -> withState<SettingsState.Content, _> {
                    if (connecting || address !is AddressEditor.Accepted) return@withState
                    val validated = address.validate()
                    val endpoint = validated.draft?.endpoint
                    updateState<SettingsState.Content, _> {
                        copy(address = validated, connection = if (endpoint == null) ConnectionStatus.Idle else ConnectionStatus.Connecting)
                    }
                    if (endpoint == null) return@withState
                    launch {
                        val finished = repository.connect(endpoint).fold(
                            onSuccess = { ConnectionStatus.Connected(it.version) },
                            onError = { cause -> if (cause is ConnectionFailure) cause.status() else throw cause },
                        )
                        updateState<SettingsState.Content, _> { copy(connection = finished) }
                    }
                }
            }
        }
    }
}
