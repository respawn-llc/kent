package sh.kent.mobile.ui

import androidx.compose.runtime.compositionLocalOf
import sh.kent.mobile.domain.UISettings

sealed interface UISettingsRead {
    val effective: UISettings

    data object Loading : UISettingsRead {
        override val effective = UISettings()
    }
    data class Loaded(override val effective: UISettings) : UISettingsRead
    data class Failed(override val effective: UISettings) : UISettingsRead
}

val LocalUse24HourClock = compositionLocalOf<Boolean> { error("Missing root clock format") }
