package sh.kent.mobile.network.datasource

import io.ktor.client.HttpClient
import io.ktor.client.engine.HttpClientEngineFactory
import io.ktor.client.plugins.websocket.DefaultClientWebSocketSession
import io.ktor.client.plugins.websocket.WebSockets
import io.ktor.client.request.prepareRequest
import io.ktor.client.request.url
import io.ktor.http.Url
import io.ktor.websocket.Frame
import io.ktor.websocket.close
import io.ktor.websocket.readBytes
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.withContext
import pro.respawn.apiresult.ApiResult
import pro.respawn.apiresult.flatMap
import pro.respawn.apiresult.mapError
import sh.kent.mobile.data.connection.datasource.ConnectionDataSource
import sh.kent.mobile.domain.ConnectionException
import sh.kent.mobile.domain.ConnectionFailure
import sh.kent.mobile.domain.Endpoint
import sh.kent.mobile.domain.PeerIdentity
import sh.kent.mobile.network.ProtocolVersion
import kotlin.uuid.Uuid

internal expect val platformEngine: HttpClientEngineFactory<*>
internal expect fun Exception.isPlatformBlock(url: Url): Boolean

internal class WebSocketConnectionDataSource : ConnectionDataSource {
    override val protocolVersion: String get() = ProtocolVersion

    private val client = HttpClient(platformEngine) {
        followRedirects = false
        install(WebSockets)
    }

    override suspend fun handshake(endpoint: Endpoint): ApiResult<PeerIdentity> {
        val correlation = Uuid.random().toString()
        val call = HandshakeBinding.encodeCall(correlation, protocolVersion)
        val target = endpoint.toUrl()
        return ApiResult {
            client.prepareRequest { url(target) }.body<DefaultClientWebSocketSession, Frame> { session ->
                try {
                    session.send(Frame.Binary(true, call))
                    session.incoming.receive()
                } finally {
                    withContext(NonCancellable) { session.close() }
                    session.incoming.cancel()
                }
            }
        }.mapError { cause ->
            val failure = if (cause.isPlatformBlock(target)) ConnectionFailure.PlatformBlocked else ConnectionFailure.Unreachable
            ConnectionException(failure, cause)
        }.flatMap { frame ->
            if (frame is Frame.Binary) {
                HandshakeBinding.decodeResult(frame.readBytes(), correlation)
            } else {
                ApiResult.Error(ConnectionException(ConnectionFailure.InvalidResponse))
            }
        }
    }
}
