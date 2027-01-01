package sh.kent.mobile.network.datasource

import io.ktor.http.DEFAULT_PORT
import io.ktor.http.URLBuilder
import io.ktor.http.URLParserException
import io.ktor.http.URLProtocol
import io.ktor.http.Url
import io.ktor.http.encodedPath
import io.ktor.http.takeFrom
import pro.respawn.apiresult.ApiResult
import pro.respawn.apiresult.orThrow
import pro.respawn.apiresult.recover
import sh.kent.mobile.domain.AddressParser
import sh.kent.mobile.domain.Endpoint
import sh.kent.mobile.domain.WebSocketTransport

internal class KtorAddressDataSource : AddressParser {
    override fun parse(text: String): Endpoint? {
        val address = text.trim()
        val transport = WebSocketTransport.entries.firstOrNull {
            address.startsWith(it.protocol.name + SchemeSeparator, ignoreCase = true)
        }
        val target = if (transport == null) address else address.drop(transport.protocol.name.length + SchemeSeparator.length)
        val authority = target.substringBefore('/')
        val path = target.drop(authority.length)
        if (path.isNotEmpty() && path != RpcPath) return null

        val normalized = if (transport == null) authority.bracketIpv6() else authority
        return parseAuthority(normalized, transport ?: WebSocketTransport.Encrypted)
    }
}

private fun parseAuthority(authority: String, transport: WebSocketTransport): Endpoint? {
    // Keep URL components such as credentials and queries out of the authority before handing it to Ktor.
    if (authority.isEmpty() || !authority.all { it.isHostCharacter() || it in ":[]" }) return null
    val builder = parseTarget(transport.protocol, authority) ?: return null
    if (!builder.host.isCompleteHost()) return null
    if (builder.host != authority) {
        val portPrefix = "${builder.host}:"
        if (!authority.startsWith(portPrefix) || !authority.drop(portPrefix.length).all { it in '0'..'9' } || builder.port <= 0) return null
    }
    return Endpoint(builder.host, builder.port.takeUnless { it == DEFAULT_PORT }, transport)
}

private val WebSocketTransport.protocol: URLProtocol
    get() = when (this) {
        WebSocketTransport.Encrypted -> URLProtocol.WSS
        WebSocketTransport.Cleartext -> URLProtocol.WS
    }

internal fun Endpoint.toUrl(): Url = URLBuilder(
    protocol = transport.protocol,
    host = host,
    port = port ?: DEFAULT_PORT,
).apply { encodedPath = RpcPath }.build()

private fun parseTarget(scheme: URLProtocol, authority: String): URLBuilder? {
    val builder = URLBuilder()
    val parsed: ApiResult<URLBuilder?> = ApiResult { builder.takeFrom("${scheme.name}$SchemeSeparator$authority$RpcPath") }
    return parsed.recover<URLParserException, URLBuilder?> { failure ->
        // Ktor wraps every throwable; only its argument validation is an invalid address.
        when (val cause = checkNotNull(failure.cause)) {
            is IllegalArgumentException -> ApiResult.Success(null)
            else -> throw cause
        }
    }.orThrow()
}

private const val SchemeSeparator = "://"
private const val RpcPath = "/rpc"
private fun String.bracketIpv6() = if (!startsWith('[') && count { it == ':' } > 1) "[$this]" else this

private fun Char.isHostCharacter() = this in '0'..'9' || this in 'a'..'z' || this in 'A'..'Z' || this in ".-"

private const val MaxHostLength = 253
private const val MaxLabelLength = 63

private fun String.isCompleteHost(): Boolean {
    if (isEmpty()) return false
    if (startsWith('[')) {
        val literal = removeSurrounding("[", "]")
        return literal != this && ':' in literal && isNumericIp(literal)
    }
    if (all { it == '.' || it in '0'..'9' }) return isNumericIp(this)
    return length <= MaxHostLength && removeSuffix(".").split('.').all { label ->
        label.length in 1..MaxLabelLength && label.first() != '-' && label.last() != '-' && label.all(Char::isHostCharacter)
    }
}

internal expect fun isNumericIp(text: String): Boolean
