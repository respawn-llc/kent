package sh.kent.mobile.settings.data

import dev.zacsweers.metro.BindingContainer
import dev.zacsweers.metro.Binds
import sh.kent.mobile.domain.AppearanceRepository
import sh.kent.mobile.domain.ConnectionRepository

@BindingContainer
interface SettingsBindings {
    @Binds fun bindAppearance(repository: StoredAppearance): AppearanceRepository
    @Binds fun bindConnection(repository: SettingsConnection): ConnectionRepository
}
