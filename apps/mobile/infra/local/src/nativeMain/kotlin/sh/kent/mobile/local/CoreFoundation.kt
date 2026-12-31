@file:OptIn(kotlinx.cinterop.ExperimentalForeignApi::class)

package sh.kent.mobile.local

import kotlinx.cinterop.MemScope
import platform.CoreFoundation.CFDictionaryCreateMutable
import platform.CoreFoundation.CFRelease
import platform.CoreFoundation.CFStringCreateWithCString
import platform.CoreFoundation.kCFStringEncodingUTF8

// Values inserted in the dictionary must outlive its use; it does not retain them.
internal fun MemScope.unretainedCFDictionary() = checkNotNull(CFDictionaryCreateMutable(null, 0, null, null)).also {
    defer { CFRelease(it) }
}

internal fun MemScope.cfString(value: String) = checkNotNull(CFStringCreateWithCString(null, value, kCFStringEncodingUTF8)).also {
    defer { CFRelease(it) }
}
