package sh.kent.mobile

import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.produceState
import platform.Foundation.NSCurrentLocaleDidChangeNotification
import platform.Foundation.NSDateFormatter
import platform.Foundation.NSLocale
import platform.Foundation.NSNotificationCenter
import platform.Foundation.NSOperationQueue
import platform.Foundation.currentLocale

private fun system24Hour(): Boolean {
    // Foundation resolves the Unicode time skeleton "j" to the locale's effective hour field.
    val pattern = checkNotNull(NSDateFormatter.dateFormatFromTemplate("j", 0u, NSLocale.currentLocale))
    var quoted = false
    for (field in pattern) {
        if (field == '\'') quoted = !quoted
        if (!quoted) {
            when (field) {
                'H', 'k' -> return true
                'h', 'K' -> return false
            }
        }
    }
    error("Missing hour field in the system clock format")
}

@Composable
internal actual fun platformAppearance(dark: Boolean): PlatformAppearance {
    val use24Hour by produceState(initialValue = system24Hour()) {
        val notifications = NSNotificationCenter.defaultCenter
        val observer = notifications.addObserverForName(NSCurrentLocaleDidChangeNotification, null, NSOperationQueue.mainQueue) {
            value = system24Hour()
        }
        awaitDispose { notifications.removeObserver(observer) }
    }
    return PlatformAppearance(use24Hour, null)
}
