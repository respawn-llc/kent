package sh.kent.mobile.database

import app.cash.sqldelight.db.QueryResult
import app.cash.sqldelight.db.SqlDriver
import app.cash.sqldelight.db.SqlSchema
import app.cash.sqldelight.driver.native.NativeSqliteDriver

actual class DatabaseDrivers {
    actual fun open(schema: SqlSchema<QueryResult.Value<Unit>>, name: String): SqlDriver = NativeSqliteDriver(schema, name)
}
