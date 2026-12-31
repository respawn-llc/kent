package sh.kent.mobile.network

import dev.zacsweers.metro.AppScope
import dev.zacsweers.metro.BindingContainer
import dev.zacsweers.metro.Provides
import dev.zacsweers.metro.SingleIn
import sh.kent.mobile.data.connection.datasource.ConnectionDataSource
import sh.kent.mobile.domain.AddressParser
import sh.kent.mobile.network.datasource.KtorAddressDataSource
import sh.kent.mobile.network.datasource.WebSocketConnectionDataSource

@BindingContainer
object NetworkBindings {
    @Provides
    fun addressParser(): AddressParser = KtorAddressDataSource()

    @Provides
    @SingleIn(AppScope::class)
    fun connectionDataSource(): ConnectionDataSource = WebSocketConnectionDataSource()
}
