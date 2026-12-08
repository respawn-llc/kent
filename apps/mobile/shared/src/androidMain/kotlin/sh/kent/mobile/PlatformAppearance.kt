package sh.kent.mobile

import android.content.Context
import android.database.ContentObserver
import android.os.Build
import android.provider.Settings
import android.text.format.DateFormat
import androidx.compose.material3.dynamicDarkColorScheme
import androidx.compose.material3.dynamicLightColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.produceState
import androidx.compose.runtime.remember
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalContext
import kotlinx.coroutines.channels.awaitClose
import kotlinx.coroutines.flow.callbackFlow

private fun Context.clockFormatChanges() = callbackFlow {
    val observer = object : ContentObserver(null) {
        override fun onChange(selfChange: Boolean) {
            trySend(DateFormat.is24HourFormat(this@clockFormatChanges))
        }
    }
    contentResolver.registerContentObserver(Settings.System.getUriFor(Settings.System.TIME_12_24), false, observer)
    trySend(DateFormat.is24HourFormat(this@clockFormatChanges))
    awaitClose { contentResolver.unregisterContentObserver(observer) }
}

@Composable
internal actual fun platformAppearance(dark: Boolean): PlatformAppearance {
    val context = LocalContext.current
    val configuration = LocalConfiguration.current
    val use24Hour by produceState(initialValue = DateFormat.is24HourFormat(context), key1 = context, key2 = configuration) {
        context.clockFormatChanges().collect { value = it }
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
