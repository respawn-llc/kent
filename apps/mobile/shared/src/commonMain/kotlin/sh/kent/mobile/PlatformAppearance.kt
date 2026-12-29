package sh.kent.mobile

import androidx.compose.material3.ColorScheme
import androidx.compose.runtime.Composable

internal data class PlatformAppearance(val use24Hour: Boolean, val deviceColors: ColorScheme?)

@Composable
internal expect fun platformAppearance(dark: Boolean): PlatformAppearance
