package sh.kent.mobile

import android.os.Build
import androidx.compose.material3.dynamicDarkColorScheme
import androidx.compose.material3.dynamicLightColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.produceState
import androidx.compose.runtime.remember
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalContext
import sh.kent.mobile.local.systemClockFormatChanges
import sh.kent.mobile.local.systemUses24Hour

@Composable
internal actual fun platformAppearance(dark: Boolean): PlatformAppearance {
    val context = LocalContext.current
    val configuration = LocalConfiguration.current
    val use24Hour by produceState(initialValue = context.systemUses24Hour(), key1 = context, key2 = configuration) {
        context.systemClockFormatChanges().collect { value = it }
    }
    val colors = remember(key1 = context, key2 = configuration, key3 = dark) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            if (dark) dynamicDarkColorScheme(context = context) else dynamicLightColorScheme(context = context)
        } else {
            null
        }
    }
    return PlatformAppearance(use24Hour, colors)
}
