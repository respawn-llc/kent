package sh.kent.mobile.local

import kotlinx.cinterop.ExperimentalForeignApi
import okio.Path.Companion.toPath
import platform.Foundation.NSApplicationSupportDirectory
import platform.Foundation.NSFileManager
import platform.Foundation.NSUserDomainMask

actual class AppStorage {
    internal actual val appearanceFile get() = applicationSupport() / AppearanceFileName
    internal val privateSettingsService = "sh.kent.mobile.private"

    @OptIn(ExperimentalForeignApi::class)
    private fun applicationSupport() = checkNotNull(
        NSFileManager.defaultManager.URLForDirectory(
            directory = NSApplicationSupportDirectory,
            inDomain = NSUserDomainMask,
            appropriateForURL = null,
            create = true,
            error = null,
        )?.path,
    ) { "Cannot locate the app's Application Support directory" }.toPath()
}
