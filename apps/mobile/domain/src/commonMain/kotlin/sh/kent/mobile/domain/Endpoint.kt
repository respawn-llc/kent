package sh.kent.mobile.domain

import io.ktor.http.URLBuilder
import io.ktor.http.URLParserException
import io.ktor.http.URLProtocol
import io.ktor.http.Url
import io.ktor.http.takeFrom
import pro.respawn.apiresult.ApiResult
import pro.respawn.apiresult.orThrow
import pro.respawn.apiresult.recover
import pro.respawn.kmmutils.inputforms.Form
import pro.respawn.kmmutils.inputforms.Input
import pro.respawn.kmmutils.inputforms.ValidationStrategy
import pro.respawn.kmmutils.inputforms.default.Rules
import kotlin.jvm.JvmInline

@ConsistentCopyVisibility
data class AddressDraft internal constructor(val text: String, val endpoint: Endpoint?)

@JvmInline
value class Endpoint private constructor(val url: Url) {
    companion object {
        fun classifyDraft(text: String): AddressDraft? {
            val address = text.trim()
            val scheme = WebSocketProtocols.firstOrNull { address.startsWith(it.name + SchemeSeparator, ignoreCase = true) }
            if (WebSocketProtocols.any { address.equals(it.name + SchemeSeparator.dropLast(1), ignoreCase = true) }) {
                return AddressDraft(text, null)
            }
            val target = if (scheme == null) address else address.drop(scheme.name.length + SchemeSeparator.length)
            val rawAuthority = target.substringBefore('/')
            val path = target.drop(rawAuthority.length)
            if (path.isNotEmpty() && (rawAuthority.isEmpty() || !RpcPath.startsWith(path))) return null

            val authority = if (scheme == null) rawAuthority.bracketIpv6Draft() else rawAuthority
            if (!authority.isAddressDraft()) {
                return if (scheme == null && rawAuthority.isTwoIpv6Groups()) AddressDraft(text, null) else null
            }
            val endpoint = if (path.isEmpty() || path == RpcPath) parse(authority, scheme ?: URLProtocol.WSS) else null
            return AddressDraft(text, endpoint)
        }

        private fun parse(authority: String, scheme: URLProtocol): Endpoint? {
            if (authorityForm(authority) !is Input.Valid) return null
            val builder = parseTarget(scheme, authority) ?: return null
            if (!builder.host.isCompleteHost()) return null
            if (builder.host != authority) {
                val portText = authority.removePrefix("${builder.host}:")
                if (portText.isEmpty() || !portText.all { it in '0'..'9' } || builder.port <= 0) return null
            }
            return Endpoint(builder.build())
        }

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
    }
}

private val WebSocketProtocols = listOf(URLProtocol.WS, URLProtocol.WSS)
private const val SchemeSeparator = "://"
private const val RpcPath = "/rpc"
private val authorityForm = Form(ValidationStrategy.FailFast, Rules.NonEmpty, Rules.NoWhitespace)

private fun String.bracketIpv6Draft() = if (count { it == ':' } > 1 && all(Char::isIpv6DraftCharacter)) "[$this]" else this

private fun String.isTwoIpv6Groups(): Boolean {
    val groups = split(':', limit = 3)
    return groups.size == 2 && groups.all { it.length in 1..4 && it.all(Char::isHexDigit) }
}

// Ktor can discard parts of malformed URLs. Account for every character before retaining a draft.
private fun String.isAddressDraft(): Boolean {
    if (!startsWith('[')) {
        return substringBefore(':').all { it.isHostDraftCharacter() } &&
            substringAfter(':', missingDelimiterValue = "").all { it.isPortDraftCharacter() }
    }
    val close = indexOf(']')
    if (close < 0) return drop(1).all { it.isIpv6DraftCharacter() }
    val suffix = substring(close + 1)
    return substring(1, close).all { it.isIpv6DraftCharacter() } &&
        (suffix.isEmpty() || (suffix.startsWith(':') && suffix.drop(1).all { it.isPortDraftCharacter() }))
}

private fun Char.isPortDraftCharacter() = this in '0'..'9' || this in ".+- "
private fun Char.isHostDraftCharacter() = this in '0'..'9' || this in 'a'..'z' || this in 'A'..'Z' || this in ".- "
private fun Char.isHexDigit() = this in '0'..'9' || this in 'a'..'f' || this in 'A'..'F'
private fun Char.isIpv6DraftCharacter() = isHexDigit() || this in ":."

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
        label.length in 1..MaxLabelLength && label.first() != '-' && label.last() != '-'
    }
}

internal expect fun isNumericIp(text: String): Boolean
