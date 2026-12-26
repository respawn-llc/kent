package sh.kent.mobile.local

import dev.zacsweers.metro.AppScope
import dev.zacsweers.metro.Inject
import dev.zacsweers.metro.SingleIn
import kotlinx.cinterop.ExperimentalForeignApi
import okio.IOException
import okio.Path.Companion.toPath
import platform.Foundation.NSApplicationSupportDirectory
import platform.Foundation.NSFileManager
import platform.Foundation.NSUserDomainMask

@Inject
@SingleIn(AppScope::class)
actual class AppStorage {
    internal actual val filesDirectory by lazy(::applicationSupport)
    internal val privateSettingsService = "sh.kent.mobile.private"

    @OptIn(ExperimentalForeignApi::class)
    private fun applicationSupport() = NSFileManager.defaultManager.URLForDirectory(
        directory = NSApplicationSupportDirectory,
        inDomain = NSUserDomainMask,
        appropriateForURL = null,
        create = true,
        error = null,
    )?.path?.toPath() ?: throw IOException("Cannot open the app's Application Support directory")
}
