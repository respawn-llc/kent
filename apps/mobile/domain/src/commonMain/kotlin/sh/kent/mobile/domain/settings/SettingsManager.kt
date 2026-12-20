package sh.kent.mobile.domain.settings

import kotlinx.coroutines.flow.Flow

interface SettingsManager<T> {
    val data: Flow<T>
    suspend fun update(transform: (T) -> T)
}

class SettingsStorageFailure(cause: Throwable) : Exception(cause)
