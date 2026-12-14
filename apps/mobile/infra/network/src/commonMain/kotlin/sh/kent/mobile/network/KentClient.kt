package sh.kent.mobile.network

import dev.zacsweers.metro.AppScope
import dev.zacsweers.metro.Inject
import dev.zacsweers.metro.SingleIn
import io.ktor.client.HttpClient
import io.ktor.client.plugins.websocket.WebSockets
import io.ktor.client.plugins.websocket.webSocket
import io.ktor.client.request.url
import io.ktor.http.encodedPath
import io.ktor.websocket.Frame
import io.ktor.websocket.readBytes
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import org.jetbrains.compose.resources.ExperimentalResourceApi
import pro.respawn.apiresult.ApiResult
import pro.respawn.apiresult.flatMap
import pro.respawn.apiresult.mapError
import sh.kent.mobile.domain.ConnectionFailure
import sh.kent.mobile.domain.Endpoint
import sh.kent.mobile.domain.PeerIdentity
import sh.kent.mobile.network.resources.Res
import kotlin.uuid.Uuid

@Inject
@SingleIn(AppScope::class)
class KentClient {
    private val client = HttpClient {
        followRedirects = false
        install(WebSockets)
    }

    suspend fun connect(endpoint: Endpoint): ApiResult<PeerIdentity> {
        val version = protocolVersion()
        val correlation = Uuid.random().toString()
        val call = HandshakeBinding.encodeCall(correlation, version)
        return ApiResult {
            var reply: Frame? = null
            client.webSocket(request = {
                url(endpoint.url)
                url { encodedPath = HandshakeBinding.Path }
            }) {
                send(Frame.Binary(true, call))
                reply = incoming.receive()
            }
            checkNotNull(reply) { "WebSocket session completed without a handshake frame" }
        }.mapError { ConnectionFailure.Unreachable(it) }.flatMap { frame ->
            if (frame is Frame.Binary) {
                HandshakeBinding.decodeResult(frame.readBytes(), correlation, version)
            } else {
                ApiResult.Error(ConnectionFailure.InvalidResponse())
            }
        }
    }
}

@OptIn(ExperimentalResourceApi::class)
private suspend fun protocolVersion(): String {
    val json = Res.readBytes("files/version.json").decodeToString()
    return Json.parseToJsonElement(json).jsonObject.getValue("version").jsonPrimitive.content
}
