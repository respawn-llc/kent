package sh.kent.mobile.local

import dev.zacsweers.metro.Inject
import kotlinx.cinterop.ExperimentalForeignApi
import okio.IOException
import okio.Path.Companion.toPath
import platform.Foundation.NSApplicationSupportDirectory
import platform.Foundation.NSFileManager
import platform.Foundation.NSUserDomainMask

actual class AppStorage @Inject constructor() {
    internal actual val appearanceFile get() = applicationSupport() / AppearanceFileName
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
