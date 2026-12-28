package sh.kent.mobile.domain

data class AddressDraft(val text: String, val endpoint: Endpoint?)

data class Endpoint(val host: String, val port: Int?, val transport: WebSocketTransport)

enum class WebSocketTransport { Encrypted, Cleartext }

fun interface AddressParser {
    fun classifyDraft(text: String): AddressDraft?
}
