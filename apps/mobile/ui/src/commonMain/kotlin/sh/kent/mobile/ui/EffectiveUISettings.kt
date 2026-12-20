package sh.kent.mobile.ui

import androidx.compose.runtime.compositionLocalOf

data class EffectiveUISettings(val dark: Boolean, val use24Hour: Boolean, val deviceColors: Boolean)

val LocalUISettings = compositionLocalOf<EffectiveUISettings> { error("Missing root UI settings") }
