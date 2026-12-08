package sh.kent.mobile.database

import android.app.Application
import app.cash.sqldelight.db.QueryResult
import app.cash.sqldelight.db.SqlDriver
import app.cash.sqldelight.db.SqlSchema
import app.cash.sqldelight.driver.android.AndroidSqliteDriver

actual class DatabaseDrivers(private val application: Application) {
    actual fun open(schema: SqlSchema<QueryResult.Value<Unit>>, name: String): SqlDriver = AndroidSqliteDriver(schema, application, name)
}
