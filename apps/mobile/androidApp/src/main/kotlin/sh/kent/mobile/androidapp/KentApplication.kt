package sh.kent.mobile.androidapp

import android.app.Application
import sh.kent.mobile.createAppGraph

class KentApplication : Application() {
    val graph by lazy { createAppGraph(filesDir.absolutePath) }
}
