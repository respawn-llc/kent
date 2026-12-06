package sh.kent.mobile.settings

import dev.zacsweers.metro.Assisted
import dev.zacsweers.metro.AssistedFactory
import dev.zacsweers.metro.AssistedInject
import kotlinx.coroutines.CoroutineScope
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

sealed interface SettingsState : MVIState {
    data object Loading : SettingsState
    data object Content : SettingsState
    data class Error(val cause: Throwable) : SettingsState
}

sealed interface SettingsIntent : MVIIntent {
    data object Loaded : SettingsIntent
    data object Reading : SettingsIntent
    data class Failed(val cause: Throwable) : SettingsIntent
    data class Theme(val value: Brightness) : SettingsIntent
    data class Clock(val value: ClockFormat) : SettingsIntent
    data class DeviceColors(val enabled: Boolean) : SettingsIntent
}

@AssistedInject
class SettingsContainer(
    @Assisted scope: CoroutineScope,
    configuration: StoreConfiguration,
    preferences: AppearanceRepository,
) : Container<SettingsState, SettingsIntent, Nothing> {
    @AssistedFactory
    fun interface Factory {
        fun create(scope: CoroutineScope): SettingsContainer
    }

    override val store = store<SettingsState, SettingsIntent, Nothing>(SettingsState.Loading, scope) {
        with(configuration) { invoke("Settings", diagnosticsSafe = false) }
        recover {
            updateState { SettingsState.Error(it) }
            null
        }
        reduce { intent ->
            when (intent) {
                SettingsIntent.Loaded -> updateState { SettingsState.Content }
                SettingsIntent.Reading -> updateState { SettingsState.Loading }
                is SettingsIntent.Failed -> throw intent.cause
                is SettingsIntent.Theme -> preferences.update { it.copy(brightness = intent.value) }
                is SettingsIntent.Clock -> preferences.update { it.copy(clock = intent.value) }
                is SettingsIntent.DeviceColors -> preferences.update { it.copy(deviceColors = intent.enabled) }
            }
        }
    }
}
