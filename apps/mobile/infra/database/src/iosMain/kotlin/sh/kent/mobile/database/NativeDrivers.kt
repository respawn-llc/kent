package sh.kent.mobile.database

import app.cash.sqldelight.driver.native.NativeSqliteDriver

fun databaseDrivers(): DatabaseDrivers = DatabaseDrivers { schema, name -> NativeSqliteDriver(schema, name) }
