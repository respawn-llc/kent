package sh.kent.mobile.androidapp

import android.app.Application
import sh.kent.mobile.arch.BuildMode
import sh.kent.mobile.createAndroidNavigation

class KentApplication : Application() {
    val navigation by lazy {
        val mode = if (BuildConfig.DEBUG) BuildMode.Debug else BuildMode.Release
        createAndroidNavigation(this, mode)
    }
}
