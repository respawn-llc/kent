package sh.kent.mobile.network.datasource

import android.security.NetworkSecurityPolicy
import io.ktor.client.engine.HttpClientEngineFactory
import io.ktor.client.engine.okhttp.OkHttp
import io.ktor.http.URLProtocol
import io.ktor.http.Url
import java.net.UnknownServiceException

internal actual val platformEngine: HttpClientEngineFactory<*> = OkHttp

internal actual fun Exception.isPlatformBlock(url: Url): Boolean = this is UnknownServiceException && url.protocol == URLProtocol.WS &&
    !NetworkSecurityPolicy.getInstance().isCleartextTrafficPermitted(url.host)
