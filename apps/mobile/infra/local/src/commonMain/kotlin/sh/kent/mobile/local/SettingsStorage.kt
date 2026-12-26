package sh.kent.mobile.local

import androidx.datastore.core.CorruptionException
import androidx.datastore.core.DataStore
import androidx.datastore.core.DataStoreFactory
import androidx.datastore.core.IOException
import androidx.datastore.core.okio.OkioStorage
import dev.zacsweers.metro.AppScope
import dev.zacsweers.metro.BindingContainer
import dev.zacsweers.metro.Provides
import dev.zacsweers.metro.SingleIn
import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.IO
import kotlinx.coroutines.flow.catch
import kotlinx.coroutines.flow.emitAll
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.withContext
import okio.FileSystem
import pro.respawn.apiresult.ApiResult
import pro.respawn.apiresult.mapError
import pro.respawn.apiresult.orThrow
import pro.respawn.apiresult.unit
import sh.kent.mobile.domain.settings.PrivateSettings
import sh.kent.mobile.domain.settings.SettingsManager
import sh.kent.mobile.domain.settings.SettingsStorageFailure
import sh.kent.mobile.domain.settings.SettingsStorageFailure.Reason
import sh.kent.mobile.domain.settings.UISettings

@BindingContainer
object LocalBindings {
    @Provides
    @SingleIn(AppScope::class)
    fun privateSettings(storage: AppStorage): SettingsManager<PrivateSettings> = storage.privateSettings(defaultValue = PrivateSettings)

    @Provides
    @SingleIn(AppScope::class)
    fun uiSettings(storage: AppStorage): SettingsManager<UISettings> = DataStoreSettingsManager {
        DataStoreFactory.create(
            storage = OkioStorage(FileSystem.SYSTEM, JsonSettingsSerializer(UISettings(), UISettings.serializer())) {
                storage.filesDirectory / "appearance.json"
            },
        )
    }
}

// Identifies the iOS Keychain item and the Android files, key alias and associated data.
internal const val PrivateSettingsAccount = "settings"

internal expect fun AppStorage.privateSettings(defaultValue: PrivateSettings): SettingsManager<PrivateSettings>

internal class DataStoreSettingsManager<T>(private val worker: CoroutineDispatcher = Dispatchers.IO, create: () -> DataStore<T>) : SettingsManager<T> {
    private val store = lazy(create)
    private suspend fun getStore() = if (store.isInitialized()) store.value else withContext(worker) { store.value }

    override val data = flow { emitAll(getStore().data) }.catch { throw if (it is Exception) it.classifyStorageFailure(Reason.Read) else it }

    override suspend fun update(transform: (T) -> T): Unit = ApiResult { getStore().updateData(transform) }.unit()
        .mapError { it.classifyStorageFailure(Reason.Write) }
        .orThrow()
}

private fun Exception.classifyStorageFailure(operation: Reason): Exception = when (this) {
    is CorruptionException -> SettingsStorageFailure(this, Reason.Corrupt)
    is IOException, is okio.IOException -> SettingsStorageFailure(this, operation)
    else -> this
}
