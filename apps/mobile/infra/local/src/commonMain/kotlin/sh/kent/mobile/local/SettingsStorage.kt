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
import pro.respawn.apiresult.mapError
import pro.respawn.apiresult.orThrow
import pro.respawn.apiresult.unit
import sh.kent.mobile.domain.settings.SettingsManager
import sh.kent.mobile.domain.settings.SettingsStorageFailure
import sh.kent.mobile.domain.settings.UISettings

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
    override val data = store.data.catch { throw if (it is Exception) it.classifyStorageFailure() else it }

    override suspend fun update(transform: (T) -> T): Unit = ApiResult { store.updateData(transform) }.unit()
        .mapError { it.classifyStorageFailure() }
        .orThrow()
}

private fun Exception.classifyStorageFailure(): Exception = if (this is IOException || this is okio.IOException) SettingsStorageFailure(this) else this
