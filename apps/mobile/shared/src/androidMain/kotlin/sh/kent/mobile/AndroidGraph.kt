package sh.kent.mobile

import android.content.Context
import android.content.pm.ApplicationInfo
import sh.kent.mobile.database.databaseDrivers

fun createAppGraph(context: Context): AppGraph = appGraph(
    context.filesDir.absolutePath,
    context.applicationInfo.flags and ApplicationInfo.FLAG_DEBUGGABLE != 0,
    databaseDrivers(context),
)
