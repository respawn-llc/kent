package sh.kent.mobile.domain.settings

import kotlinx.coroutines.flow.Flow

interface SettingsManager<T> {
    val data: Flow<T>
    suspend fun update(transform: (T) -> T)
}

class SettingsStorageFailure(cause: Throwable, val reason: Reason = Reason.Access) : Exception(cause) {
    enum class Reason { Access, Read, Write, Corrupt }
}
