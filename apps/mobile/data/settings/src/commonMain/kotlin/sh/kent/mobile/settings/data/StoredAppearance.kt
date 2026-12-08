package sh.kent.mobile.settings.data

import sh.kent.mobile.domain.Appearance
import sh.kent.mobile.domain.AppearanceRepository
import sh.kent.mobile.local.appearanceStorage

class StoredAppearance(directory: String) : AppearanceRepository {
    private val store = appearanceStorage(directory)
    override val appearance = store.data
    override suspend fun update(transform: (Appearance) -> Appearance) {
        store.updateData(transform)
    }
}
