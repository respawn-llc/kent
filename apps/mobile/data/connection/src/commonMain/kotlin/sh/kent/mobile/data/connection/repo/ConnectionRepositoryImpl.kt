package sh.kent.mobile.data.connection.repo

import pro.respawn.apiresult.ApiResult
import pro.respawn.apiresult.flatMap
import sh.kent.mobile.data.connection.datasource.ConnectionDataSource
import sh.kent.mobile.domain.ConnectionException
import sh.kent.mobile.domain.ConnectionFailure
import sh.kent.mobile.domain.Endpoint
import sh.kent.mobile.domain.PeerIdentity
import sh.kent.mobile.domain.repo.ConnectionRepository

internal class ConnectionRepositoryImpl(private val source: ConnectionDataSource) : ConnectionRepository {
    override suspend fun connect(endpoint: Endpoint): ApiResult<PeerIdentity> = source.handshake(endpoint).flatMap { identity ->
        if (identity.version == source.protocolVersion) {
            ApiResult.Success(identity)
        } else {
            ApiResult.Error(
                ConnectionException(
                    ConnectionFailure.InvalidResponse,
                    IllegalArgumentException("Handshake success has an incompatible protocol version"),
                ),
            )
        }
    }
}
