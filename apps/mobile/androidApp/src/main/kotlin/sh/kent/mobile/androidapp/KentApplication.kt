package sh.kent.mobile.androidapp

import android.app.Application
import sh.kent.mobile.AndroidApp
import sh.kent.mobile.arch.BuildFlags

class KentApplication : Application() {
    val app by lazy { AndroidApp(this, if (BuildConfig.DEBUG) BuildFlags.Debug else BuildFlags.Release) }
}
