package sh.kent.mobile.domain

import kotlinx.coroutines.flow.Flow
import kotlinx.serialization.Serializable

@Serializable
enum class Brightness { System, Light, Dark }

@Serializable
enum class ClockFormat { System, Hours12, Hours24 }

// Settings are written as a whole record. Keep collections and usage history in the database.
@Serializable
data class UISettings(
    val brightness: Brightness = Brightness.System,
    val clock: ClockFormat = ClockFormat.System,
    val deviceColors: Boolean = false,
)

interface SettingsManager<T> {
    val data: Flow<T>
    suspend fun update(transform: (T) -> T)
}

class SettingsStorageFailure(cause: Throwable) : Exception(cause)
