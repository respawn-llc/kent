package sh.kent.mobile.local

import android.content.Context
import android.database.ContentObserver
import android.provider.Settings
import android.text.format.DateFormat
import kotlinx.coroutines.channels.awaitClose
import kotlinx.coroutines.flow.callbackFlow

fun Context.systemUses24Hour(): Boolean = DateFormat.is24HourFormat(this)

fun Context.systemClockFormatChanges() = callbackFlow {
    val observer = object : ContentObserver(null) {
        override fun onChange(selfChange: Boolean) {
            trySend(systemUses24Hour())
        }
    }
    contentResolver.registerContentObserver(Settings.System.getUriFor(Settings.System.TIME_12_24), false, observer)
    trySend(systemUses24Hour())
    awaitClose { contentResolver.unregisterContentObserver(observer) }
}
