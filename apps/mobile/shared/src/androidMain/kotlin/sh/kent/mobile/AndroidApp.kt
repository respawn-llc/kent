package sh.kent.mobile

import android.app.Application
import sh.kent.mobile.arch.BuildMode
import sh.kent.mobile.database.DatabaseDrivers
import sh.kent.mobile.local.AppStorage
import sh.kent.mobile.navigation.NavigationComponent

fun createAndroidNavigation(application: Application, mode: BuildMode): (NavigationComponent) -> AppNavigation =
    appNavigationFactory(AppStorage(application), mode, DatabaseDrivers(application))::create
