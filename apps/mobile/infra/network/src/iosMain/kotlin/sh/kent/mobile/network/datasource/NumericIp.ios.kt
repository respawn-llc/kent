package sh.kent.mobile.network.datasource

import kotlinx.cinterop.ExperimentalForeignApi
import kotlinx.cinterop.alloc
import kotlinx.cinterop.memScoped
import kotlinx.cinterop.ptr
import platform.darwin.inet_pton
import platform.posix.AF_INET
import platform.posix.AF_INET6
import platform.posix.in6_addr
import platform.posix.in_addr

@OptIn(ExperimentalForeignApi::class)
internal actual fun isNumericIp(text: String): Boolean = memScoped {
    if (':' in text) {
        inet_pton(AF_INET6, text, alloc<in6_addr>().ptr) == 1
    } else {
        inet_pton(AF_INET, text, alloc<in_addr>().ptr) == 1
    }
}
