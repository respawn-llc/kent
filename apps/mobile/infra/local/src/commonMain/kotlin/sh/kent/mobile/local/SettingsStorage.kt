package sh.kent.mobile.local

import androidx.datastore.core.DataStore
import androidx.datastore.core.DataStoreFactory
import androidx.datastore.core.IOException
import androidx.datastore.core.okio.OkioStorage
import dev.zacsweers.metro.AppScope
import dev.zacsweers.metro.BindingContainer
import dev.zacsweers.metro.Provides
import dev.zacsweers.metro.SingleIn
import kotlinx.coroutines.flow.catch
import okio.FileSystem
import pro.respawn.apiresult.ApiResult
import pro.respawn.apiresult.orElse
import pro.respawn.apiresult.unit
import sh.kent.mobile.domain.SettingsManager
import sh.kent.mobile.domain.SettingsStorageFailure
import sh.kent.mobile.domain.UISettings

@BindingContainer
object LocalBindings {
    @Provides
    @SingleIn(AppScope::class)
    fun uiSettings(storage: AppStorage): SettingsManager<UISettings> = DataStoreSettingsManager(
        DataStoreFactory.create(
            storage = OkioStorage(FileSystem.SYSTEM, JsonSettingsSerializer(UISettings(), UISettings.serializer())) {
                storage.appearanceFile
            },
        ),
    )
}

internal class DataStoreSettingsManager<T>(private val store: DataStore<T>) : SettingsManager<T> {
    override val data = store.data.catch { throw it.classifyStorageFailure() }

    override suspend fun update(transform: (T) -> T): Unit = ApiResult { store.updateData(transform) }.unit().orElse { throw it.classifyStorageFailure() }
}

private fun Throwable.classifyStorageFailure(): Throwable = if (this is IOException || this is okio.IOException) SettingsStorageFailure(this) else this
