package sh.kent.mobile.domain.settings

import kotlinx.serialization.Serializable

@Serializable
enum class Brightness { System, Light, Dark }

@Serializable
enum class ClockFormat { System, Hours12, Hours24 }
