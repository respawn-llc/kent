package sh.kent.mobile.local

import android.app.Application
import dev.zacsweers.metro.Inject
import okio.Path.Companion.toOkioPath

actual class AppStorage @Inject constructor(private val application: Application) {
    internal val filesDirectory get() = application.filesDir.toOkioPath()
    internal actual val appearanceFile get() = filesDirectory / AppearanceFileName
}
