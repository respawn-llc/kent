package sh.kent.mobile.domain

import java.net.InetAddress
import java.net.UnknownHostException

private const val IPv4Octets = 4

internal actual fun isNumericAddress(host: String): Boolean {
    // A colon forces the JVM IPv6 literal parser without a DNS lookup.
    if (':' in host) {
        return try {
            InetAddress.getByName(host)
            true
        } catch (_: UnknownHostException) {
            false
        }
    }
    val octets = host.split('.')
    return octets.size == IPv4Octets && octets.all { it.toIntOrNull() in 0..255 && it == it.toInt().toString() }
}
