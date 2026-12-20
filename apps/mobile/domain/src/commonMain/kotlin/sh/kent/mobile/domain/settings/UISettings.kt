package sh.kent.mobile.domain.settings

import kotlinx.serialization.Serializable

// Settings are written as a whole record. Keep collections and usage history in the database.
@Serializable
data class UISettings(val brightness: Brightness = Brightness.System, val clock: ClockFormat = ClockFormat.System, val deviceColors: Boolean = false)
