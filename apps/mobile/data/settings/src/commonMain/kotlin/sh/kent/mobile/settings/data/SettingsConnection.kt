package sh.kent.mobile.settings.data

import io.ktor.http.URLProtocol
import io.ktor.http.Url
import pro.respawn.apiresult.ApiResult
import sh.kent.mobile.domain.ConnectionFailure
import sh.kent.mobile.domain.ConnectionRepository
import sh.kent.mobile.network.KentClient

class SettingsConnection(private val client: KentClient, private val allowPlaintext: Boolean) : ConnectionRepository {
    override suspend fun connect(url: Url) = if (!allowPlaintext && url.protocol != URLProtocol.WSS) {
        ApiResult.Error(ConnectionFailure.EncryptionRequired())
    } else {
        client.connect(url)
    }
}
