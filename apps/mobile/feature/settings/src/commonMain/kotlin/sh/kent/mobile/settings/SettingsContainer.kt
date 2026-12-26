package sh.kent.mobile.settings

import com.arkivanov.essenty.statekeeper.StateKeeper
import dev.zacsweers.metro.Assisted
import dev.zacsweers.metro.AssistedFactory
import dev.zacsweers.metro.AssistedInject
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.launch
import kotlinx.serialization.Serializable
import kotlinx.serialization.Transient
import pro.respawn.apiresult.fold
import pro.respawn.flowmvi.api.Container
import pro.respawn.flowmvi.api.MVIIntent
import pro.respawn.flowmvi.api.MVIState
import pro.respawn.flowmvi.dsl.store
import pro.respawn.flowmvi.dsl.updateState
import pro.respawn.flowmvi.dsl.withState
import pro.respawn.flowmvi.essenty.plugins.keepState
import pro.respawn.flowmvi.plugins.asyncInit
import pro.respawn.flowmvi.plugins.recover
import pro.respawn.flowmvi.plugins.reduce
import pro.respawn.kmmutils.inputforms.Input
import pro.respawn.kmmutils.inputforms.Rule
import pro.respawn.kmmutils.inputforms.ValidationError
import pro.respawn.kmmutils.inputforms.dsl.empty
import pro.respawn.kmmutils.inputforms.dsl.emptyInput
import pro.respawn.kmmutils.inputforms.dsl.validate
import sh.kent.mobile.arch.StoreConfiguration
import sh.kent.mobile.arch.configure
import sh.kent.mobile.domain.AddressDraft
import sh.kent.mobile.domain.ConnectionException
import sh.kent.mobile.domain.ConnectionFailure
import sh.kent.mobile.domain.ConnectionRepository
import sh.kent.mobile.domain.Endpoint
import sh.kent.mobile.domain.settings.Brightness
import sh.kent.mobile.domain.settings.ClockFormat
import sh.kent.mobile.domain.settings.SettingsManager
import sh.kent.mobile.domain.settings.SettingsStorageFailure
import sh.kent.mobile.domain.settings.UISettings
import sh.kent.mobile.domain.validation.Validations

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

@Serializable
data class SettingsState(
    @Serializable(with = InputSerializer::class) val address: Input = empty(),
    @Transient val appearance: AppearanceState = AppearanceState.Loading,
    @Transient val connection: ConnectionStatus = ConnectionStatus.Idle,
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
    @Assisted stateKeeper: StateKeeper,
    repository: ConnectionRepository,
    configuration: StoreConfiguration,
    preferences: SettingsManager<UISettings>,
) : Container<SettingsState, SettingsIntent, Nothing> {
    @AssistedFactory
    fun interface Factory {
        fun create(scope: CoroutineScope, stateKeeper: StateKeeper): SettingsContainer
    }

    override val store = store<SettingsState, SettingsIntent, Nothing>(SettingsState(), scope) {
        configure(configuration, name = "Settings")
        // Connect must validate the last edit delivered before the click.
        configure { parallelIntents = false }
        keepState(stateKeeper, SettingsState.serializer())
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
                                if (!address.hasRejectedEdit && intent.draft.text == address.value) return@updateState this
                                intent.draft.text.emptyInput()
                            }
                            is SettingsIntent.AddressEdited.Rejected -> address.value.validate(rejectedAddressEdit)
                        }
                        copy(address = edited, connection = ConnectionStatus.Idle)
                    }
                    is SettingsIntent.ConnectClicked -> {
                        if (connecting || address.hasRejectedEdit) return@withState
                        val draft = Endpoint.classifyDraft(address.value)
                        val validated = Validations.serverAddress(draft)
                        val endpoint = draft?.endpoint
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
}

internal class RejectedAddressEdit(value: String) : ValidationError.Generic(value)

private val rejectedAddressEdit = Rule { sequenceOf(RejectedAddressEdit(it)) }

internal val Input.hasRejectedEdit: Boolean get() = this is Input.Invalid && errors.any { it is RejectedAddressEdit }
