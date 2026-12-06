package sh.kent.mobile

import androidx.compose.material3.ColorScheme
import androidx.compose.runtime.Composable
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

internal data class AppearanceSnapshot(val read: PreferenceRead, val effective: Appearance)

internal val LocalAppearance = staticCompositionLocalOf<AppearanceProjection> { error("Missing root appearance") }

internal data class PlatformAppearance(val use24Hour: Boolean, val deviceColors: ColorScheme?)

@Composable
internal expect fun platformAppearance(dark: Boolean): PlatformAppearance
