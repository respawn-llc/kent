package sh.kent.mobile.androidapp

import android.app.Application
import android.content.pm.ApplicationInfo
import sh.kent.mobile.createAppGraph

class KentApplication : Application() {
    val graph by lazy { createAppGraph(filesDir.absolutePath, applicationInfo.flags and ApplicationInfo.FLAG_DEBUGGABLE != 0) }
}
