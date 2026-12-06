package sh.kent.mobile.domain

import pro.respawn.kmmutils.inputforms.Form
import pro.respawn.kmmutils.inputforms.Input
import pro.respawn.kmmutils.inputforms.ValidationStrategy
import pro.respawn.kmmutils.inputforms.default.Rules

enum class TransportSecurity { Encrypted, Unencrypted }

private val hostForm = Form(ValidationStrategy.FailFast, Rules.NonEmpty, Rules.NoWhitespace)
private const val MaxHostLength = 253

private fun String.isValidHost(): Boolean {
    if (hostForm(this) !is Input.Valid) return false
    if (':' in this || all { it == '.' || it in '0'..'9' }) return isNumericAddress(this)
    return length <= MaxHostLength && removeSuffix(".").split('.').all { label ->
        label.length in 1..63 && label.first() != '-' && label.last() != '-' &&
            label.all { it in 'a'..'z' || it in 'A'..'Z' || it in '0'..'9' || it == '-' }
    }
}

internal expect fun isNumericAddress(host: String): Boolean

class Endpoint private constructor(val host: String, val port: Int, val security: TransportSecurity) {
    companion object {
        private fun validatedHost(host: String): String? {
            val bare = host.removeSurrounding("[", "]")
            if (bare != host && ':' !in bare) return null
            return bare.takeIf { '[' !in it && ']' !in it && it.isValidHost() }
        }
        fun acceptsHost(host: String): Boolean = validatedHost(host) != null
        fun portNumber(port: String): Int? = port.takeIf { text -> text.all { it in '0'..'9' } }
            ?.toIntOrNull()
            ?.takeIf { it in 1..65_535 }

        fun parse(host: String, port: String, security: TransportSecurity): Endpoint? {
            val address = validatedHost(host) ?: return null
            return portNumber(port)?.let { Endpoint(address, it, security) }
        }
    }
}
