package sh.kent.mobile.domain

private const val IPv6Groups = 8
private const val IPv4Octets = 4
private const val MaxGroupLength = 4

private fun String.isIPv4(): Boolean {
    val octets = split('.')
    return octets.size == IPv4Octets && octets.all { it.toIntOrNull() in 0..255 && it == it.toInt().toString() }
}

internal fun isNumericAddress(host: String): Boolean {
    if (':' !in host) return host.isIPv4()
    val halves = host.split("::", limit = 2)
    var groups = 0
    for ((halfIndex, half) in halves.withIndex()) {
        if (half.isEmpty()) continue
        val parts = half.split(':')
        for ((index, group) in parts.withIndex()) {
            groups += when {
                group.length in 1..MaxGroupLength && group.all { it in '0'..'9' || it in 'a'..'f' || it in 'A'..'F' } -> 1
                halfIndex == halves.lastIndex && index == parts.lastIndex && group.isIPv4() -> 2
                else -> return false
            }
        }
    }
    return if (halves.size == 2) groups < IPv6Groups else groups == IPv6Groups
}
