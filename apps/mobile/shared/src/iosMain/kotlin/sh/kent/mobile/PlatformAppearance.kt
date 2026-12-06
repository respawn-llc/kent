package sh.kent.mobile

import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.produceState
import platform.Foundation.NSCurrentLocaleDidChangeNotification
import platform.Foundation.NSNotificationCenter
import platform.Foundation.NSOperationQueue
import androidx.compose.runtime.staticCompositionLocalOf

internal val LocalSystem24Hour = staticCompositionLocalOf<() -> Boolean> { error("Missing system clock") }

@Composable
internal actual fun platformAppearance(dark: Boolean): PlatformAppearance {
    val system24Hour = LocalSystem24Hour.current
    val use24Hour by produceState(system24Hour()) {
        val notifications = NSNotificationCenter.defaultCenter
        val observer = notifications.addObserverForName(NSCurrentLocaleDidChangeNotification, null, NSOperationQueue.mainQueue) {
            value = system24Hour()
        }
        awaitDispose { notifications.removeObserver(observer) }
    }
    return PlatformAppearance(use24Hour, null)
}
