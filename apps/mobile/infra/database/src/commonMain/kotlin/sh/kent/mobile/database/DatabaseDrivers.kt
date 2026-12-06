package sh.kent.mobile.database

import app.cash.sqldelight.db.QueryResult
import app.cash.sqldelight.db.SqlDriver
import app.cash.sqldelight.db.SqlSchema

fun interface DatabaseDrivers {
    fun open(schema: SqlSchema<QueryResult.Value<Unit>>, name: String): SqlDriver
}
