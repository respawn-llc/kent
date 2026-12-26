package sh.kent.mobile.network

import dev.zacsweers.metro.BindingContainer
import dev.zacsweers.metro.Binds
import sh.kent.mobile.domain.ConnectionRepository

@BindingContainer
interface NetworkBindings {
    @Binds fun bindConnection(client: KentClient): ConnectionRepository
}
