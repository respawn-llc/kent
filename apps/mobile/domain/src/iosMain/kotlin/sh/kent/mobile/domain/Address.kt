package sh.kent.mobile.domain

import kotlinx.cinterop.ExperimentalForeignApi
import kotlinx.cinterop.alloc
import kotlinx.cinterop.memScoped
import kotlinx.cinterop.ptr
import platform.posix.AF_INET
import platform.posix.AF_INET6
import platform.posix.in6_addr
import platform.posix.in_addr
import platform.darwin.inet_pton

@OptIn(ExperimentalForeignApi::class)
internal actual fun isNumericAddress(host: String): Boolean = memScoped {
    if (':' in host) {
        inet_pton(AF_INET6, host, alloc<in6_addr>().ptr) == 1
    } else {
        inet_pton(AF_INET, host, alloc<in_addr>().ptr) == 1
    }
}
