package sh.kent.mobile.domain

data class Endpoint(val host: String, val port: Int?, val transport: WebSocketTransport)

enum class WebSocketTransport { Encrypted, Cleartext }

fun interface AddressParser {
    fun parse(text: String): Endpoint?
}
