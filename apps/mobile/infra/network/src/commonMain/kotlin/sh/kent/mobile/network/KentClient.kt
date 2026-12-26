package sh.kent.mobile.network

import dev.zacsweers.metro.AppScope
import dev.zacsweers.metro.Inject
import dev.zacsweers.metro.SingleIn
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
import sh.kent.mobile.domain.ConnectionException
import sh.kent.mobile.domain.ConnectionFailure
import sh.kent.mobile.domain.ConnectionRepository
import sh.kent.mobile.domain.Endpoint
import sh.kent.mobile.domain.PeerIdentity
import kotlin.uuid.Uuid

internal expect val platformEngine: HttpClientEngineFactory<*>
internal expect fun Exception.isPlatformBlock(url: Url): Boolean

@Inject
@SingleIn(AppScope::class)
class KentClient : ConnectionRepository {
    private val client = HttpClient(platformEngine) {
        followRedirects = false
        install(WebSockets)
    }

    override suspend fun connect(endpoint: Endpoint): ApiResult<PeerIdentity> {
        val correlation = Uuid.random().toString()
        val call = HandshakeBinding.encodeCall(correlation, ProtocolVersion)
        return ApiResult {
            client.prepareRequest { url(endpoint.url) }.body<DefaultClientWebSocketSession, Frame> { session ->
                try {
                    session.send(Frame.Binary(true, call))
                    session.incoming.receive()
                } finally {
                    withContext(NonCancellable) { session.close() }
                    session.incoming.cancel()
                }
            }
        }.mapError { cause ->
            val failure = if (cause.isPlatformBlock(endpoint.url)) ConnectionFailure.PlatformBlocked else ConnectionFailure.Unreachable
            ConnectionException(failure, cause)
        }.flatMap { frame ->
            if (frame is Frame.Binary) {
                HandshakeBinding.decodeResult(frame.readBytes(), correlation, ProtocolVersion)
            } else {
                ApiResult.Error(ConnectionException(ConnectionFailure.InvalidResponse))
            }
        }
    }
}
