package sh.kent.mobile.local

import android.app.Application
import dev.zacsweers.metro.AppScope
import dev.zacsweers.metro.Inject
import dev.zacsweers.metro.SingleIn
import okio.Path
import okio.Path.Companion.toOkioPath

@Inject
@SingleIn(AppScope::class)
actual class AppStorage(application: Application) {
    private val directory = storageLazy { application.filesDir.toOkioPath() }

    internal actual suspend fun filesDirectory(): Path = directory()
}
