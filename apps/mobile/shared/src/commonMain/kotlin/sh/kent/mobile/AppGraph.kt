package sh.kent.mobile

import co.touchlab.kermit.Logger
import dev.zacsweers.metro.BindingContainer
import sh.kent.mobile.arch.StoreBindings
import sh.kent.mobile.domain.settings.PrivateSettings
import sh.kent.mobile.domain.settings.SettingsManager
import sh.kent.mobile.domain.settings.UISettings
import sh.kent.mobile.local.LocalBindings
import sh.kent.mobile.local.PrivateBindings
import sh.kent.mobile.settings.data.SettingsBindings

@BindingContainer(includes = [LocalBindings::class, PrivateBindings::class, SettingsBindings::class, StoreBindings::class])
internal object AppBindings

internal interface AppGraph {
    val navigation: AppNavigation.Factory
    val privateSettings: SettingsManager<PrivateSettings>
    val uiSettings: SettingsManager<UISettings>
}

internal fun AppGraph.navigationFactory(): AppNavigation.Factory {
    Logger.setTag("Kent")
    return navigation
}
