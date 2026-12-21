package sh.kent.mobile.domain

import pro.respawn.apiresult.ApiResult

data class PeerIdentity(val serverId: String, val version: String)

sealed interface ConnectionFailure {
    data class VersionMismatch(val required: String) : ConnectionFailure
    data object Unreachable : ConnectionFailure
    data object InvalidResponse : ConnectionFailure
    data object Server : ConnectionFailure
    data object EncryptionRequired : ConnectionFailure
    data object PlatformBlocked : ConnectionFailure
}

class ConnectionException(val failure: ConnectionFailure, cause: Exception? = null) : Exception(null, cause)

fun interface ConnectionRepository {
    suspend fun connect(endpoint: Endpoint): ApiResult<PeerIdentity>
}
