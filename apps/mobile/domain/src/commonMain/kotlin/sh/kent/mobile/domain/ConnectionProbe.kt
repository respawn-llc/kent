package sh.kent.mobile.domain

import pro.respawn.apiresult.ApiResult

data class PeerIdentity(val serverId: String, val version: String)

sealed class ProbeFailure : Exception() {
    data class VersionMismatch(val required: String) : ProbeFailure()
    data class Unreachable(override val cause: Exception) : ProbeFailure()
    data class InvalidResponse(override val cause: Exception? = null) : ProbeFailure()
    data class Server(val code: String, val payload: ByteArray) : ProbeFailure()
    data object LocalAccessDenied : ProbeFailure()
    data object EncryptionRequired : ProbeFailure()
}

fun interface ConnectionProbe {
    suspend fun test(endpoint: Endpoint): ApiResult<PeerIdentity>
}
