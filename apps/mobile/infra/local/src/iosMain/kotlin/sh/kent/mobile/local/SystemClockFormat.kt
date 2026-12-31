package sh.kent.mobile.local

import co.touchlab.kermit.Logger
import kotlinx.coroutines.channels.awaitClose
import kotlinx.coroutines.flow.callbackFlow
import kotlinx.coroutines.flow.conflate
import platform.Foundation.NSCurrentLocaleDidChangeNotification
import platform.Foundation.NSDateFormatter
import platform.Foundation.NSLocale
import platform.Foundation.NSNotificationCenter
import platform.Foundation.NSOperationQueue
import platform.Foundation.currentLocale
import pro.respawn.apiresult.ApiResult
import pro.respawn.apiresult.orThrow
import pro.respawn.apiresult.recover

fun systemUses24Hour(isDebug: Boolean): Boolean = ApiResult { hourCycleUses24Hours() }.recover<IllegalStateException, _> { cause ->
    if (isDebug) throw cause
    Logger.e(cause) { "Could not resolve the system hour cycle" }
    ApiResult.Success(false)
}.orThrow()

fun systemClockFormatChanges(isDebug: Boolean) = callbackFlow {
    val notifications = NSNotificationCenter.defaultCenter
    val observer = notifications.addObserverForName(NSCurrentLocaleDidChangeNotification, null, NSOperationQueue.mainQueue) {
        trySend(systemUses24Hour(isDebug))
    }
    awaitClose { notifications.removeObserver(observer) }
}.conflate()

private fun hourCycleUses24Hours(): Boolean {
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
