package sh.kent.mobile.domain

import io.ktor.http.Url
import pro.respawn.apiresult.ApiResult

data class PeerIdentity(val serverId: String, val version: String)

sealed class ConnectionFailure : Exception() {
    data class VersionMismatch(val required: String) : ConnectionFailure()
    data class Unreachable(override val cause: Exception) : ConnectionFailure()
    data class InvalidResponse(override val cause: Exception? = null) : ConnectionFailure()
    data class Server(val code: String, val payload: ByteArray) : ConnectionFailure()
    class EncryptionRequired : ConnectionFailure()
}

fun interface ConnectionRepository {
    suspend fun connect(url: Url): ApiResult<PeerIdentity>
}
