package sh.kent.mobile

import kotlinx.coroutines.CoroutineScope
import pro.respawn.flowmvi.api.MVIIntent
import pro.respawn.flowmvi.api.MVIState
import pro.respawn.flowmvi.dsl.store
import pro.respawn.flowmvi.plugins.init
import pro.respawn.flowmvi.plugins.recover
import pro.respawn.flowmvi.plugins.reduce
import sh.kent.mobile.arch.StoreConfiguration
import sh.kent.mobile.domain.Appearance
import sh.kent.mobile.domain.AppearanceRepository
import sh.kent.mobile.ui.PreferenceRead

internal data class AppearanceSnapshot(val read: PreferenceRead = PreferenceRead.Loading, val effective: Appearance = Appearance()) : MVIState

internal data object ReadAppearance : MVIIntent

internal fun appearanceReader(scope: CoroutineScope, configuration: StoreConfiguration, preferences: AppearanceRepository) =
    store<AppearanceSnapshot, ReadAppearance, Nothing>(AppearanceSnapshot(), scope) {
        with(configuration) { invoke("Appearance", diagnosticsSafe = false) }
        configure { parallelIntents = false }
        init { intent(ReadAppearance) }
        recover { cause ->
            updateState { copy(read = PreferenceRead.Failed(cause) { intent(ReadAppearance) }) }
            null
        }
        reduce {
            updateState { copy(read = PreferenceRead.Loading) }
            preferences.appearance.collect { appearance ->
                updateState { AppearanceSnapshot(PreferenceRead.Loaded(appearance), appearance) }
            }
        }
    }
