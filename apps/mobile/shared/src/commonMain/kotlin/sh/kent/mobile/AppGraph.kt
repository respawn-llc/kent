package sh.kent.mobile

import co.touchlab.kermit.Logger
import dev.zacsweers.metro.AppScope
import dev.zacsweers.metro.BindingContainer
import dev.zacsweers.metro.Provides
import dev.zacsweers.metro.SingleIn
import kotlinx.coroutines.flow.catch
import pro.respawn.flowmvi.savedstate.api.Saver
import sh.kent.mobile.arch.BuildFlags
import sh.kent.mobile.domain.ConnectionRepository
import sh.kent.mobile.domain.settings.PrivateSettings
import sh.kent.mobile.domain.settings.SettingsManager
import sh.kent.mobile.domain.settings.SettingsStorageFailure
import sh.kent.mobile.domain.settings.UISettings
import sh.kent.mobile.local.AppStorage
import sh.kent.mobile.local.LocalBindings
import sh.kent.mobile.local.saver
import sh.kent.mobile.network.KentClient
import sh.kent.mobile.settings.SettingsState

@BindingContainer(includes = [LocalBindings::class])
internal object AppBindings {
    @Provides fun connection(client: KentClient): ConnectionRepository = client

    @Provides
    @SingleIn(AppScope::class)
    fun settingsSaver(storage: AppStorage): Saver<SettingsState> = storage.saver(SettingsState.serializer(), "Settings")
}

internal interface AppGraph {
    val navigation: AppNavigation.Factory
    val privateSettings: SettingsManager<PrivateSettings>
    val uiSettings: SettingsManager<UISettings>
}

internal fun BuildFlags.configureLogging() = if (isDebug) Logger.setTag("Kent") else Logger.setLogWriters(emptyList())

internal fun AppGraph.appearance() = uiSettings.data.catch { cause ->
    if (cause !is SettingsStorageFailure) throw cause
    Logger.e(cause) { "Could not load UI settings" }
    emit(UISettings())
}
