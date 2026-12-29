package sh.kent.mobile.network.datasource

import io.ktor.client.engine.HttpClientEngineFactory
import io.ktor.client.engine.darwin.Darwin
import io.ktor.client.engine.darwin.DarwinHttpRequestException
import io.ktor.http.Url
import platform.Foundation.NSURLErrorAppTransportSecurityRequiresSecureConnection
import platform.Foundation.NSURLErrorDomain

internal actual val platformEngine: HttpClientEngineFactory<*> = Darwin

internal actual fun Exception.isPlatformBlock(url: Url): Boolean = this is DarwinHttpRequestException && origin.domain == NSURLErrorDomain &&
    origin.code == NSURLErrorAppTransportSecurityRequiresSecureConnection.toLong()
