package sh.kent.mobile.network

import com.squareup.wire.ProtoAdapter
import com.squareup.wire.ProtoReader
import com.squareup.wire.ProtoWriter
import okio.Buffer
import okio.ByteString
import pro.respawn.apiresult.ApiResult
import pro.respawn.apiresult.flatMap
import pro.respawn.apiresult.mapError
import sh.kent.mobile.domain.ConnectionException
import sh.kent.mobile.domain.ConnectionFailure
import sh.kent.mobile.domain.PeerIdentity

private const val Operation = "kent.api.connection.connection_service.handshake"
private const val PayloadTag = 3

// Temporary binding for ConnectionService.Handshake (KENT-844).
internal object HandshakeBinding {
    fun encodeCall(correlation: String, version: String): ByteArray {
        // HandshakeRequest, Call, and Envelope, from innermost to outermost.
        val request = message { ProtoAdapter.STRING.encodeWithTag(this, 1, version) }
        val call = message {
            ProtoAdapter.STRING.encodeWithTag(this, 1, Operation)
            ProtoAdapter.STRING.encodeWithTag(this, 2, correlation)
            ProtoAdapter.BYTES.encodeWithTag(this, PayloadTag, request)
        }
        return message { ProtoAdapter.BYTES.encodeWithTag(this, 1, call) }.toByteArray()
    }

    fun decodeResult(bytes: ByteArray, correlation: String, version: String): ApiResult<PeerIdentity> = ApiResult {
        ReplyDecoder().decode(bytes, correlation, version)
    }.mapError { ConnectionException(ConnectionFailure.InvalidResponse, it) }.flatMap { it }

    private inline fun message(write: ProtoWriter.() -> Unit): ByteString {
        val buffer = Buffer()
        ProtoWriter(buffer).write()
        return buffer.readByteString()
    }
}

private class ReplyDecoder {
    private val unknownFields = mutableListOf<ByteString>()

    fun decode(bytes: ByteArray, correlation: String, version: String): ApiResult<PeerIdentity> {
        val payload = ProtoReader(Buffer().write(bytes)).readPayload(correlation)
        return ProtoReader(Buffer().write(payload)).readOutcome(version)
    }

    private inline fun ProtoReader.readFields(crossinline read: (Int) -> Unit) {
        val unknown = forEachTag { read(it) }
        if (unknown.size > 0) unknownFields.add(unknown)
    }

    private fun ProtoReader.readPayload(expectedCorrelation: String): ByteString {
        var result: ResultFields? = null
        readFields { tag ->
            when (tag) {
                2 -> result = readResultFields(result)
                1, NotificationEventTag, TransportFailureTag -> {
                    result = null
                    ProtoAdapter.BYTES.decode(this)
                }
                else -> readUnknownField(tag)
            }
        }
        val response = requireNotNull(result) { "Expected a result envelope" }
        require(response.operation == Operation) { "Result operation does not match the handshake" }
        require(response.correlation == expectedCorrelation) { "Result correlation does not match the call" }
        return requireNotNull(response.payload) { "Result has no payload" }
    }

    private fun ProtoReader.readResultFields(previous: ResultFields?): ResultFields {
        var op = previous?.operation
        var correlation = previous?.correlation
        var payload = previous?.payload
        readFields { tag ->
            when (tag) {
                1 -> op = ProtoAdapter.STRING.decode(this)
                2 -> correlation = ProtoAdapter.STRING.decode(this)
                PayloadTag -> payload = ProtoAdapter.BYTES.decode(this)
                else -> readUnknownField(tag)
            }
        }
        return ResultFields(op, correlation, payload)
    }

    private fun ProtoReader.readOutcome(version: String): ApiResult<PeerIdentity> {
        var outcome: Outcome? = null
        readFields { tag ->
            val previous = outcome
            when (tag) {
                1 -> outcome = Outcome.Success(readIdentity(if (previous is Outcome.Success) previous.identity else null))
                2 -> outcome = Outcome.Error(readErrorDetails(if (previous is Outcome.Error) previous.error else null))
                else -> readUnknownField(tag)
            }
        }
        return when (val reply = requireNotNull(outcome) { "Handshake has no outcome" }) {
            is Outcome.Success -> {
                val identity = requireNotNull(reply.identity) { "Handshake success has no identity" }
                require(identity.version == version) { "Handshake success has an incompatible protocol version" }
                ApiResult.Success(identity)
            }
            is Outcome.Error -> ApiResult.Error(reply.error.failure(unknownFields.toList()))
        }
    }

    private fun ProtoReader.readIdentity(previous: PeerIdentity?): PeerIdentity? {
        var identity = previous
        readFields { tag ->
            when (tag) {
                1 -> {
                    var version = identity?.version.orEmpty()
                    var serverId = identity?.serverId.orEmpty()
                    readFields { field ->
                        when (field) {
                            1 -> version = ProtoAdapter.STRING.decode(this)
                            2 -> serverId = ProtoAdapter.STRING.decode(this)
                            ServerPidTag -> ProtoAdapter.INT32.decode(this)
                            PersistenceRootIdTag -> ProtoAdapter.STRING.decode(this)
                            else -> readUnknownField(field)
                        }
                    }
                    identity = PeerIdentity(serverId, version)
                }
                else -> readUnknownField(tag)
            }
        }
        return identity
    }

    private fun ProtoReader.readErrorDetails(previous: OperationError?): OperationError {
        var code = previous?.code
        var detail = previous?.detail
        readFields { tag ->
            when (tag) {
                1 -> code = ProtoAdapter.STRING.decode(this)
                2 -> {
                    val previousDetail = detail
                    var required = if (previousDetail is Detail.VersionMismatch) previousDetail.required else null
                    readFields { field ->
                        when (field) {
                            1 -> required = ProtoAdapter.STRING.decode(this)
                            else -> readUnknownField(field)
                        }
                    }
                    detail = Detail.VersionMismatch(required.orEmpty())
                }
                InternalFailureTag -> {
                    readInternalFailure()
                    detail = Detail.InternalFailure
                }
                else -> readUnknownField(tag)
            }
        }
        return OperationError(code, detail)
    }

    private fun ProtoReader.readInternalFailure() = readFields { tag ->
        when (tag) {
            1, 2 -> ProtoAdapter.STRING.decode(this)
            SessionTargetTag -> readSessionTarget()
            else -> readUnknownField(tag)
        }
    }

    private fun ProtoReader.readSessionTarget() = readFields { stage ->
        when (stage) {
            1 -> readFields { readUnknownField(it) }
            2 -> ProtoAdapter.STRING.decode(this)
            ProjectedSessionTag -> readFields { identity ->
                when (identity) {
                    1 -> ProtoAdapter.STRING.decode(this)
                    2 -> ProtoAdapter.INT64.decode(this)
                    else -> readUnknownField(identity)
                }
            }
            else -> readUnknownField(stage)
        }
    }

    // Wire returns only the fields it didn't recognize, independently of the reply's backing array.
    private class HandshakeDiagnostics(val code: String, val unknownFields: List<ByteString>) : Exception()

    private data class ResultFields(val operation: String?, val correlation: String?, val payload: ByteString?)

    private data class OperationError(val code: String?, val detail: Detail?) {
        fun failure(unknownFields: List<ByteString>): ConnectionException {
            require(!code.isNullOrEmpty()) { "Handshake error has no code" }
            val failure = if (code == "protocol_version_mismatch") {
                require(detail is Detail.VersionMismatch) { "Missing protocol-version mismatch detail" }
                ConnectionFailure.VersionMismatch(detail.required)
            } else {
                require(code != "internal_failure" || detail is Detail.InternalFailure) { "Missing internal failure detail" }
                ConnectionFailure.Server
            }
            return ConnectionException(failure, HandshakeDiagnostics(code, unknownFields))
        }
    }

    private sealed interface Outcome {
        data class Success(val identity: PeerIdentity?) : Outcome
        data class Error(val error: OperationError) : Outcome
    }

    private sealed interface Detail {
        data class VersionMismatch(val required: String) : Detail
        data object InternalFailure : Detail
    }

    private companion object {
        const val NotificationEventTag = 3
        const val TransportFailureTag = 4
        const val ServerPidTag = 3
        const val PersistenceRootIdTag = 4
        const val InternalFailureTag = 3
        const val SessionTargetTag = 3
        const val ProjectedSessionTag = 3
    }
}
