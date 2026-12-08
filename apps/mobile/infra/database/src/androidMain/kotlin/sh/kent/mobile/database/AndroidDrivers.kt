package sh.kent.mobile.database

import android.content.Context
import app.cash.sqldelight.driver.android.AndroidSqliteDriver

fun databaseDrivers(context: Context): DatabaseDrivers = DatabaseDrivers { schema, name ->
    AndroidSqliteDriver(schema, context.applicationContext, name)
}
