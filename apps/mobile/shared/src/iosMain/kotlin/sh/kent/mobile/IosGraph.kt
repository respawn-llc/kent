package sh.kent.mobile

import sh.kent.mobile.database.databaseDrivers

fun createAppGraph(directory: String, debug: Boolean): AppGraph = appGraph(directory, debug, databaseDrivers())
