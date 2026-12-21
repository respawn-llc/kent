package sh.kent.mobile.settings

import dev.zacsweers.metro.Assisted
import dev.zacsweers.metro.AssistedFactory
import dev.zacsweers.metro.AssistedInject
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.launch
import pro.respawn.apiresult.fold
import pro.respawn.flowmvi.api.Container
import pro.respawn.flowmvi.api.DelicateStoreApi
import pro.respawn.flowmvi.api.MVIIntent
import pro.respawn.flowmvi.api.MVIState
import pro.respawn.flowmvi.dsl.state
import pro.respawn.flowmvi.dsl.store
import pro.respawn.flowmvi.dsl.updateState
import pro.respawn.flowmvi.dsl.withState
import pro.respawn.flowmvi.plugins.asyncInit
import pro.respawn.flowmvi.plugins.recover
import pro.respawn.flowmvi.plugins.reduce
import sh.kent.mobile.arch.StoreConfiguration
import sh.kent.mobile.arch.configure
import sh.kent.mobile.domain.AddressDraft
import sh.kent.mobile.domain.ConnectionException
import sh.kent.mobile.domain.ConnectionFailure
import sh.kent.mobile.domain.ConnectionRepository
import sh.kent.mobile.domain.settings.Brightness
import sh.kent.mobile.domain.settings.ClockFormat
import sh.kent.mobile.domain.settings.SettingsManager
import sh.kent.mobile.domain.settings.SettingsStorageFailure
import sh.kent.mobile.domain.settings.UISettings

sealed interface ConnectionStatus {
    data object Idle : ConnectionStatus
    data object Connecting : ConnectionStatus
    data class Connected(val version: String) : ConnectionStatus
    data class Failed(val failure: ConnectionFailure) : ConnectionStatus
}

sealed interface AppearanceState {
    data object Loading : AppearanceState
    data class Content(val preferences: UISettings) : AppearanceState
    data object Error : AppearanceState
}

data class SettingsState(
    val address: AddressEditor,
    val appearance: AppearanceState = AppearanceState.Loading,
    val connection: ConnectionStatus = ConnectionStatus.Idle,
) : MVIState {
    val connecting: Boolean get() = connection is ConnectionStatus.Connecting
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
    @Assisted checkpoint: SettingsCheckpoint?,
    repository: ConnectionRepository,
    configuration: StoreConfiguration,
    preferences: SettingsManager<UISettings>,
) : Container<SettingsState, SettingsIntent, Nothing> {
    @AssistedFactory
    fun interface Factory {
        fun create(scope: CoroutineScope, checkpoint: SettingsCheckpoint?): SettingsContainer
    }

    override val store = store<SettingsState, SettingsIntent, Nothing>(SettingsState(checkpoint?.restore() ?: AddressEditor.Accepted()), scope) {
        configure(configuration, name = "Settings")
        configure { parallelIntents = false }
        recover {
            if (it !is SettingsStorageFailure) return@recover it
            updateState { copy(appearance = AppearanceState.Error) }
            null
        }
        asyncInit {
            preferences.data.collect { saved ->
                updateState { if (appearance is AppearanceState.Error) this else copy(appearance = AppearanceState.Content(saved)) }
            }
        }
        reduce { intent ->
            withState {
                if (appearance !is AppearanceState.Content) return@withState
                when (intent) {
                    is SettingsIntent.ThemeSelected -> preferences.update { it.copy(brightness = intent.value) }
                    is SettingsIntent.ClockFormatSelected -> preferences.update { it.copy(clock = intent.value) }
                    is SettingsIntent.DeviceColorsChanged -> preferences.update { it.copy(deviceColors = intent.enabled) }
                    is SettingsIntent.AddressEdited -> updateState {
                        if (connecting) return@updateState this
                        val edited = when (intent) {
                            is SettingsIntent.AddressEdited.Admitted -> {
                                if (address is AddressEditor.Accepted && intent.draft.text == address.text) return@updateState this
                                AddressEditor.Accepted(intent.draft)
                            }
                            is SettingsIntent.AddressEdited.Rejected -> AddressEditor.Rejected(address.draft)
                        }
                        copy(address = edited, connection = ConnectionStatus.Idle)
                    }
                    is SettingsIntent.ConnectClicked -> {
                        if (connecting || address !is AddressEditor.Accepted) return@withState
                        val validated = address.validate()
                        val endpoint = validated.draft?.endpoint
                        updateState {
                            copy(address = validated, connection = if (endpoint == null) ConnectionStatus.Idle else ConnectionStatus.Connecting)
                        }
                        if (endpoint == null) return@withState
                        launch {
                            val finished = repository.connect(endpoint).fold(
                                onSuccess = { ConnectionStatus.Connected(it.version) },
                                onError = { cause -> if (cause is ConnectionException) ConnectionStatus.Failed(cause.failure) else throw cause },
                            )
                            updateState { copy(connection = finished) }
                        }
                    }
                }
            }
        }
    }

    @OptIn(DelicateStoreApi::class)
    fun checkpoint(): SettingsCheckpoint = store.state.address.checkpoint()
}
