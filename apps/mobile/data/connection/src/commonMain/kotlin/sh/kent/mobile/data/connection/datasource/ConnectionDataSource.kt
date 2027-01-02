package sh.kent.mobile.data.connection.datasource

import pro.respawn.apiresult.ApiResult
import sh.kent.mobile.domain.Endpoint
import sh.kent.mobile.domain.PeerIdentity

interface ConnectionDataSource {
    val protocolVersion: String

    suspend fun handshake(endpoint: Endpoint): ApiResult<PeerIdentity>
}
