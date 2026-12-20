package sh.kent.mobile.local

import dev.zacsweers.metro.AppScope
import dev.zacsweers.metro.BindingContainer
import dev.zacsweers.metro.Provides
import dev.zacsweers.metro.SingleIn
import sh.kent.mobile.domain.settings.PrivateSettings
import sh.kent.mobile.domain.settings.SettingsManager

// Selects the iOS Keychain item and contributes to the Android file names, key alias, and associated data.
internal const val PrivateSettingsAccount = "settings"

@BindingContainer
object PrivateBindings {
    @Provides
    @SingleIn(AppScope::class)
    fun privateSettings(storage: AppStorage): SettingsManager<PrivateSettings> = storage.privateSettings(defaultValue = PrivateSettings)
}

internal expect fun AppStorage.privateSettings(defaultValue: PrivateSettings): SettingsManager<PrivateSettings>
