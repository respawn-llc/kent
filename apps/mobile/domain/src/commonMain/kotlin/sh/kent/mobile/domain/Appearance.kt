package sh.kent.mobile.domain

import kotlinx.coroutines.flow.Flow
import kotlinx.serialization.Serializable

@Serializable
enum class Brightness { System, Light, Dark }

@Serializable
enum class ClockFormat { System, Hours12, Hours24 }

@Serializable
data class Appearance(
    val brightness: Brightness = Brightness.System,
    val clock: ClockFormat = ClockFormat.System,
    val deviceColors: Boolean = false,
)

interface AppearanceRepository {
    val appearance: Flow<Appearance>
    suspend fun update(transform: (Appearance) -> Appearance)
}
