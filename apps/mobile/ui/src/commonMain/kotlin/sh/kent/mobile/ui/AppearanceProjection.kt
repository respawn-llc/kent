package sh.kent.mobile.ui

import androidx.compose.runtime.staticCompositionLocalOf
import sh.kent.mobile.domain.Appearance

sealed interface PreferenceRead {
    data object Loading : PreferenceRead
    data class Loaded(val appearance: Appearance) : PreferenceRead
    data class Failed(val cause: Throwable, val retry: () -> Unit) : PreferenceRead
}

data class AppearanceProjection(
    val read: PreferenceRead,
    val dark: Boolean,
    val use24Hour: Boolean,
    val supportsDeviceColors: Boolean,
)

val LocalAppearance = staticCompositionLocalOf<AppearanceProjection> { error("Missing root appearance") }
