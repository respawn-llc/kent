package sh.kent.mobile.settings.data

import androidx.datastore.core.DataStore
import dev.zacsweers.metro.Inject
import sh.kent.mobile.domain.Appearance
import sh.kent.mobile.domain.AppearanceRepository

@Inject
class StoredAppearance(private val store: DataStore<Appearance>) : AppearanceRepository {
    override val appearance = store.data
    override suspend fun update(transform: (Appearance) -> Appearance) {
        store.updateData(transform)
    }
}
