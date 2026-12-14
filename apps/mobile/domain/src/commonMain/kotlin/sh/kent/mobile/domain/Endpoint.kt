package sh.kent.mobile.domain

import io.ktor.http.URLBuilder
import io.ktor.http.URLParserException
import io.ktor.http.URLProtocol
import io.ktor.http.Url
import io.ktor.http.takeFrom
import pro.respawn.apiresult.ApiResult
import pro.respawn.apiresult.orElse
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
            val scheme = WebSocketProtocols.firstOrNull { text.startsWith(it.name + SchemeSeparator, ignoreCase = true) }
            if (WebSocketProtocols.any { text.equals(it.name + SchemeSeparator.dropLast(1), ignoreCase = true) }) {
                return AddressDraft(text, null)
            }
            val authority = when {
                scheme != null -> text.drop(scheme.name.length + SchemeSeparator.length)
                text.count { it == ':' } > 1 && text.all { it.isIpv6DraftCharacter() } -> "[$text]"
                else -> text
            }
            if (!authority.isAddressDraft()) {
                val groups = text.split(':', limit = 3)
                return if (scheme == null && groups.size == 2 && groups.all { it.length in 1..4 && it.all(Char::isHexDigit) }) {
                    AddressDraft(text, null)
                } else {
                    null
                }
            }
            return AddressDraft(text, parse(authority, scheme ?: URLProtocol.WSS))
        }

        private fun parse(authority: String, scheme: URLProtocol): Endpoint? {
            if (authorityForm(authority) !is Input.Valid) return null
            val builder = ApiResult { URLBuilder().takeFrom(scheme.name + SchemeSeparator + authority) }.orElse { cause ->
                if (cause is URLParserException) return null
                throw cause
            }
            if (!builder.host.isCompleteHost()) return null
            if (builder.host != authority) {
                val portText = authority.removePrefix("${builder.host}:")
                if (portText.isEmpty() || !portText.all { it in '0'..'9' }) return null
                if (builder.port <= 0) return null
            }
            return Endpoint(builder.build())
        }
    }
}

private val WebSocketProtocols = listOf(URLProtocol.WS, URLProtocol.WSS)
private const val SchemeSeparator = "://"
private val authorityForm = Form(ValidationStrategy.FailFast, Rules.NonEmpty, Rules.NoWhitespace)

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
