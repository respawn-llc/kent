package sh.kent.mobile.settings

import co.touchlab.kermit.Logger
import dev.zacsweers.metro.Assisted
import dev.zacsweers.metro.AssistedFactory
import dev.zacsweers.metro.AssistedInject
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.launch
import pro.respawn.apiresult.ApiResult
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
    data class Error(val form: Content, val cause: Throwable) : SettingsState
}

sealed interface SettingsIntent : MVIIntent {
    data object Retry : SettingsIntent
    data class Theme(val value: Brightness) : SettingsIntent
    data class Clock(val value: ClockFormat) : SettingsIntent
    data class DeviceColors(val enabled: Boolean) : SettingsIntent
    data class Edit(val draft: AddressDraft?) : SettingsIntent
    data object Connect : SettingsIntent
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
            from = { checkpoint -> checkpoint.restore().also { saver.save(it.addressEditor.checkpoint()) } },
            to = { it?.addressEditor?.checkpoint() },
        )
        with(configuration) { invoke("Settings", saver = settingsSaver) }
        configure { parallelIntents = false }
        recover {
            if (it is SettingsStorageFailure) Logger.e(it) { "Could not save UI settings" }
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
                is SettingsIntent.Edit -> updateState<SettingsState.Content, _> {
                    if (connecting) return@updateState this
                    val edited = intent.draft?.let { AddressEditor.Accepted(it) } ?: AddressEditor.Rejected(address.draft)
                    saver.save(edited.checkpoint())
                    copy(address = edited, connection = ConnectionStatus.Idle)
                }
                SettingsIntent.Connect -> withState<SettingsState.Content, _> {
                    if (connecting || address !is AddressEditor.Accepted) return@withState
                    val validated = address.validate()
                    val url = validated.draft?.url
                    updateState<SettingsState.Content, _> {
                        saver.save(validated.checkpoint())
                        copy(address = validated, connection = if (url == null) ConnectionStatus.Idle else ConnectionStatus.Connecting)
                    }
                    if (url == null) return@withState
                    launch {
                        val finished = ApiResult {
                            repository.connect(url).fold(
                                onSuccess = { ConnectionStatus.Connected(it.version) },
                                onError = { cause ->
                                    if (cause is ConnectionFailure) cause.status() else throw cause
                                },
                            )
                        }
                        updateState {
                            finished.fold(
                                onSuccess = {
                                    when (this) {
                                        is SettingsState.Content -> copy(connection = it)
                                        is SettingsState.Error -> copy(form = form.copy(connection = it))
                                    }
                                },
                                onError = {
                                    val form = when (this) {
                                        is SettingsState.Content -> this
                                        is SettingsState.Error -> form
                                    }
                                    SettingsState.Error(form.copy(connection = ConnectionStatus.Idle), it)
                                },
                            )
                        }
                    }
                }
            }
        }
    }
}
