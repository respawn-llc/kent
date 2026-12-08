package sh.kent.mobile.domain

import io.ktor.http.DEFAULT_PORT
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

@ConsistentCopyVisibility
data class AddressDraft internal constructor(val text: String, val url: Url?)

object Endpoint {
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
        if (!authority.isAddressDraft()) return null
        if (authorityForm(authority) !is Input.Valid) return AddressDraft(text, null)
        val absolute = (scheme ?: URLProtocol.WSS).name + SchemeSeparator + authority
        val builder = ApiResult { URLBuilder().takeFrom(absolute) }.orElse { cause ->
            if (cause is URLParserException) return AddressDraft(text, null)
            throw cause
        }
        if (!builder.host.isCompleteHost()) return AddressDraft(text, null)
        if (builder.host != authority &&
            (builder.port == DEFAULT_PORT || !authority.drop(builder.host.length + 1).all { it in '0'..'9' })
        ) {
            return AddressDraft(text, null)
        }
        return AddressDraft(text, builder.build())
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
        return literal != this && ':' in literal && literal.isNumericAddress()
    }
    if (all { it == '.' || it in '0'..'9' }) return isNumericAddress()
    return length <= MaxHostLength && removeSuffix(".").split('.').all { label ->
        label.length in 1..MaxLabelLength && label.first() != '-' && label.last() != '-'
    }
}

private const val IPv6Groups = 8
private const val IPv4Octets = 4
private const val MaxGroupLength = 4

private fun String.isIPv4(): Boolean {
    val octets = split('.')
    return octets.size == IPv4Octets && octets.all { it.toIntOrNull() in 0..255 && it == it.toInt().toString() }
}

private fun String.isNumericAddress(): Boolean {
    if (':' !in this) return isIPv4()
    val halves = split("::", limit = 2)
    var groups = 0
    for ((halfIndex, half) in halves.withIndex()) {
        if (half.isEmpty()) continue
        val parts = half.split(':')
        for ((index, group) in parts.withIndex()) {
            groups += when {
                group.length in 1..MaxGroupLength && group.all { it.isHexDigit() } -> 1
                halfIndex == halves.lastIndex && index == parts.lastIndex && group.isIPv4() -> 2
                else -> return false
            }
        }
    }
    return if (halves.size == 2) groups < IPv6Groups else groups == IPv6Groups
}
