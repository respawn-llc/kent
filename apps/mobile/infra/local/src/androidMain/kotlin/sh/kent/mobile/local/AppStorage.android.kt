package sh.kent.mobile.local

import android.app.Application
import okio.Path.Companion.toOkioPath

actual class AppStorage(private val application: Application) {
    internal actual val appearanceFile get() = application.filesDir.toOkioPath() / AppearanceFileName
}
