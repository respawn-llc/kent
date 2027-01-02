package sh.kent.mobile.data.connection

import dev.zacsweers.metro.BindingContainer
import dev.zacsweers.metro.Provides
import sh.kent.mobile.data.connection.datasource.ConnectionDataSource
import sh.kent.mobile.data.connection.repo.ConnectionRepositoryImpl
import sh.kent.mobile.domain.repo.ConnectionRepository

@BindingContainer
object ConnectionBindings {
    @Provides
    fun connectionRepository(source: ConnectionDataSource): ConnectionRepository = ConnectionRepositoryImpl(source)
}
