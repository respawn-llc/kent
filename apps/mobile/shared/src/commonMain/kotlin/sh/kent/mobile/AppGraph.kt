package sh.kent.mobile

import dev.zacsweers.metro.DependencyGraph
import dev.zacsweers.metro.Provides
import dev.zacsweers.metro.createGraphFactory
import sh.kent.mobile.arch.StoreConfiguration
import sh.kent.mobile.database.DatabaseDrivers
import sh.kent.mobile.domain.AppearanceRepository
import sh.kent.mobile.domain.ConnectionRepository
import sh.kent.mobile.domain.PrivateStores
import sh.kent.mobile.local.privateStores
import sh.kent.mobile.network.KentClient
import sh.kent.mobile.settings.SettingsContainer
import sh.kent.mobile.settings.data.StoredAppearance
import sh.kent.mobile.settings.data.SettingsConnection

@DependencyGraph
interface AppGraph {
    val configuration: StoreConfiguration
    val preferences: AppearanceRepository
    val settings: SettingsContainer.Factory
    val privateData: PrivateStores
    val databases: DatabaseDrivers
    val debug: Boolean

    @DependencyGraph.Factory
    fun interface Factory {
        fun create(
            @Provides preferences: AppearanceRepository,
            @Provides configuration: StoreConfiguration,
            @Provides connection: ConnectionRepository,
            @Provides privateData: PrivateStores,
            @Provides databases: DatabaseDrivers,
            @Provides debug: Boolean,
        ): AppGraph
    }
}

internal fun appGraph(directory: String, debug: Boolean, drivers: DatabaseDrivers): AppGraph = createGraphFactory<AppGraph.Factory>().create(
    preferences = StoredAppearance(directory),
    configuration = StoreConfiguration(debug),
    connection = SettingsConnection(KentClient(), allowPlaintext = debug),
    privateData = privateStores(directory),
    databases = drivers,
    debug = debug,
)
