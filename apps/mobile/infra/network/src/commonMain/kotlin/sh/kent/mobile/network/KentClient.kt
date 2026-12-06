package sh.kent.mobile.network

import io.ktor.client.HttpClient
import io.ktor.client.plugins.websocket.WebSockets
import io.ktor.client.plugins.websocket.webSocket
import io.ktor.client.request.url
import io.ktor.http.URLProtocol
import io.ktor.http.encodedPath
import io.ktor.websocket.Frame
import io.ktor.websocket.WebSocketSession
import io.ktor.websocket.readBytes
import kent.api.connection.HandshakeRequest
import kent.api.shared.Call
import kent.api.shared.Envelope
import kotlinx.coroutines.CancellationException
import pro.respawn.apiresult.ApiResult
import sh.kent.mobile.domain.ConnectionProbe
import sh.kent.mobile.domain.Endpoint
import sh.kent.mobile.domain.PeerIdentity
import sh.kent.mobile.domain.ProbeFailure
import sh.kent.mobile.domain.TransportSecurity
import sh.kent.mobile.network.generated.HandshakeOperation
import kotlin.uuid.Uuid

class KentClient(private val debug: Boolean) : ConnectionProbe {
    private val client = HttpClient { install(WebSockets) }

    override suspend fun test(endpoint: Endpoint): ApiResult<PeerIdentity> {
        if (!debug && endpoint.security == TransportSecurity.Unencrypted) return ApiResult.Error(ProbeFailure.EncryptionRequired)
        return try {
            var outcome: ApiResult<PeerIdentity>? = null
            client.webSocket(request = {
                url {
                    protocol = if (endpoint.security == TransportSecurity.Encrypted) URLProtocol.WSS else URLProtocol.WS
                    host = endpoint.host
                    port = endpoint.port
                    encodedPath = HandshakeOperation.path
                }
            }) { outcome = handshake(this) }
            checkNotNull(outcome)
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            ApiResult.Error(ProbeFailure.Unreachable(e))
        }
    }
}

suspend fun handshake(session: WebSocketSession): ApiResult<PeerIdentity> {
    val correlation = Uuid.random().toString()
    val request = HandshakeOperation.request.encodeByteString(HandshakeRequest(HandshakeOperation.version))
    val call = Call(HandshakeOperation.name, correlation, request)
    session.send(Frame.Binary(true, Envelope.ADAPTER.encode(Envelope(call = call))))
    val frame = session.incoming.receive()
    if (frame !is Frame.Binary) return ApiResult.Error(ProbeFailure.InvalidResponse())
    return try {
        val result = requireNotNull(Envelope.ADAPTER.decode(frame.readBytes()).result)
        require(result.correlation == correlation && result.operation == HandshakeOperation.name)
        val payload = requireNotNull(result.payload)
        val reply = HandshakeOperation.result.decode(payload)
        val error = reply.error
        if (error == null) {
            val identity = requireNotNull(reply.success?.identity)
            require(identity.protocol_version == HandshakeOperation.version && identity.server_id.isNotBlank() && identity.pid > 0)
            ApiResult.Success(PeerIdentity(identity.server_id, identity.protocol_version))
        } else {
            require(error.code.isNotBlank())
            when (error.code) {
                HandshakeOperation.protocol_version_mismatch -> {
                    val version = requireNotNull(error.protocol_version_mismatch).required_protocol_version
                    require(version.isNotBlank())
                    ApiResult.Error(ProbeFailure.VersionMismatch(version))
                }
                else -> {
                    if (error.code == HandshakeOperation.internal_failure) requireNotNull(error.internal_failure)
                    ApiResult.Error(ProbeFailure.Server(error.code, payload.toByteArray()))
                }
            }
        }
    } catch (e: CancellationException) {
        throw e
    } catch (e: Exception) {
        ApiResult.Error(ProbeFailure.InvalidResponse(e))
    }
}
