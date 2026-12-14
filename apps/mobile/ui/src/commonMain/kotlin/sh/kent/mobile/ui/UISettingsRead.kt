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

data class EffectiveUISettings(val dark: Boolean, val use24Hour: Boolean, val deviceColors: Boolean)

val LocalUISettings = compositionLocalOf<EffectiveUISettings> { error("Missing root UI settings") }
