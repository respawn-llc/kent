package sh.kent.mobile

import co.touchlab.kermit.Logger
import dev.zacsweers.metro.BindingContainer
import kotlinx.coroutines.flow.catch
import sh.kent.mobile.arch.StoreBindings
import sh.kent.mobile.domain.settings.PrivateSettings
import sh.kent.mobile.domain.settings.SettingsManager
import sh.kent.mobile.domain.settings.SettingsStorageFailure
import sh.kent.mobile.domain.settings.UISettings
import sh.kent.mobile.local.LocalBindings
import sh.kent.mobile.local.PrivateBindings
import sh.kent.mobile.network.NetworkBindings

@BindingContainer(includes = [LocalBindings::class, PrivateBindings::class, NetworkBindings::class, StoreBindings::class])
internal object AppBindings

internal interface AppGraph {
    val navigation: AppNavigation.Factory
    val privateSettings: SettingsManager<PrivateSettings>
    val uiSettings: SettingsManager<UISettings>
}

internal fun AppGraph.appearance() = uiSettings.data.catch { cause ->
    if (cause !is SettingsStorageFailure) throw cause
    Logger.e(cause) { "Could not load UI settings" }
    emit(UISettings())
}
