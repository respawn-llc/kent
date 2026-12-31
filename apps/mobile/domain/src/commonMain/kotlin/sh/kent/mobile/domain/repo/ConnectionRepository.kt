package sh.kent.mobile.domain.repo

import pro.respawn.apiresult.ApiResult
import sh.kent.mobile.domain.Endpoint
import sh.kent.mobile.domain.PeerIdentity

fun interface ConnectionRepository {
    suspend fun connect(endpoint: Endpoint): ApiResult<PeerIdentity>
}
