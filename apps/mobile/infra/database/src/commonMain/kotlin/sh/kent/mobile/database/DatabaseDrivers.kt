package sh.kent.mobile.database

import androidx.sqlite.driver.bundled.BundledSQLiteDriver
import app.cash.sqldelight.db.QueryResult
import app.cash.sqldelight.db.SqlDriver
import app.cash.sqldelight.db.SqlSchema
import com.eygraber.sqldelight.androidx.driver.AndroidxSqliteDatabaseType
import com.eygraber.sqldelight.androidx.driver.AndroidxSqliteDriver
import dev.zacsweers.metro.Inject
import sh.kent.mobile.local.AppStorage
import sh.kent.mobile.local.databasePath

@Inject
class DatabaseDrivers(private val storage: AppStorage) {
    fun open(schema: SqlSchema<QueryResult.AsyncValue<Unit>>, name: String): SqlDriver = AndroidxSqliteDriver(
        driver = BundledSQLiteDriver(),
        databaseType = AndroidxSqliteDatabaseType.FileProvider { storage.databasePath(name) },
        schema = schema,
    )
}
