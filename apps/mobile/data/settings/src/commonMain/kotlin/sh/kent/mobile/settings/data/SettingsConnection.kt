package sh.kent.mobile.settings.data

import dev.zacsweers.metro.Inject
import io.ktor.http.URLProtocol
import pro.respawn.apiresult.ApiResult
import sh.kent.mobile.arch.BuildFlags
import sh.kent.mobile.domain.ConnectionException
import sh.kent.mobile.domain.ConnectionFailure
import sh.kent.mobile.domain.ConnectionRepository
import sh.kent.mobile.domain.Endpoint
import sh.kent.mobile.network.KentClient

@Inject
class SettingsConnection(private val client: KentClient, private val buildFlags: BuildFlags) : ConnectionRepository {
    override suspend fun connect(endpoint: Endpoint) = if (!buildFlags.isDebug && endpoint.url.protocol != URLProtocol.WSS) {
        ApiResult.Error(ConnectionException(ConnectionFailure.EncryptionRequired))
    } else {
        client.connect(endpoint)
    }
}
