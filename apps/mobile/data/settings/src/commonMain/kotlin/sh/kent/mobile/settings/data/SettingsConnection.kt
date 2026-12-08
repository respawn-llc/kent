package sh.kent.mobile.settings.data

import dev.zacsweers.metro.Inject
import io.ktor.http.URLProtocol
import io.ktor.http.Url
import pro.respawn.apiresult.ApiResult
import sh.kent.mobile.arch.BuildMode
import sh.kent.mobile.domain.ConnectionFailure
import sh.kent.mobile.domain.ConnectionRepository
import sh.kent.mobile.network.KentClient

@Inject
class SettingsConnection(
    private val client: KentClient,
    private val mode: BuildMode,
) : ConnectionRepository {
    override suspend fun connect(url: Url) = if (!mode.debuggable && url.protocol != URLProtocol.WSS) {
        ApiResult.Error(ConnectionFailure.EncryptionRequired())
    } else {
        client.connect(url)
    }
}
