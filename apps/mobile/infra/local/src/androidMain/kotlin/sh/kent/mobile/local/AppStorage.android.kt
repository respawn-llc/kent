package sh.kent.mobile.local

import android.app.Application
import dev.zacsweers.metro.Inject
import okio.Path.Companion.toOkioPath

@Inject
actual class AppStorage(private val application: Application) {
    internal actual val filesDirectory get() = application.filesDir.toOkioPath()
}
