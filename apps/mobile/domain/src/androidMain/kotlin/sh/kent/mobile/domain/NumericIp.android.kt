package sh.kent.mobile.domain

import com.google.common.net.InetAddresses

internal actual fun isNumericIp(text: String): Boolean = InetAddresses.isInetAddress(text)
