package sh.kent.mobile

import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.produceState
import androidx.compose.runtime.remember
import sh.kent.mobile.local.systemClockFormatChanges
import sh.kent.mobile.local.systemUses24Hour

@Composable
internal actual fun platformAppearance(dark: Boolean): PlatformAppearance {
    val initial = remember { systemUses24Hour(iosBuildFlags.isDebug) }
    val use24Hour by produceState(initialValue = initial) {
        systemClockFormatChanges(iosBuildFlags.isDebug).collect { value = it }
    }
    return PlatformAppearance(use24Hour, null)
}
