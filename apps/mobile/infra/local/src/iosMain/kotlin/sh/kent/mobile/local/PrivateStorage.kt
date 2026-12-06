@file:OptIn(kotlinx.cinterop.ExperimentalForeignApi::class)

package sh.kent.mobile.local

import kotlinx.cinterop.COpaquePointer
import kotlinx.cinterop.COpaquePointerVar
import kotlinx.cinterop.MemScope
import kotlinx.cinterop.addressOf
import kotlinx.cinterop.alloc
import kotlinx.cinterop.memScoped
import kotlinx.cinterop.ptr
import kotlinx.cinterop.readBytes
import kotlinx.cinterop.reinterpret
import kotlinx.cinterop.usePinned
import kotlinx.cinterop.value
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import kotlinx.serialization.KSerializer
import kotlinx.serialization.json.Json
import platform.CoreFoundation.CFDataCreate
import platform.CoreFoundation.CFDataGetBytePtr
import platform.CoreFoundation.CFDataGetLength
import platform.CoreFoundation.CFDictionaryCreateMutable
import platform.CoreFoundation.CFDictionarySetValue
import platform.CoreFoundation.CFMutableDictionaryRef
import platform.CoreFoundation.CFRelease
import platform.CoreFoundation.CFStringCreateWithCString
import platform.CoreFoundation.kCFBooleanTrue
import platform.CoreFoundation.kCFStringEncodingUTF8
import platform.Security.SecItemAdd
import platform.Security.SecItemCopyMatching
import platform.Security.SecItemDelete
import platform.Security.SecItemUpdate
import platform.Security.errSecItemNotFound
import platform.Security.errSecSuccess
import platform.Security.kSecAttrAccessible
import platform.Security.kSecAttrAccessibleWhenUnlockedThisDeviceOnly
import platform.Security.kSecAttrAccount
import platform.Security.kSecAttrService
import platform.Security.kSecClass
import platform.Security.kSecClassGenericPassword
import platform.Security.kSecReturnData
import platform.Security.kSecValueData
import sh.kent.mobile.domain.PrivateStore
import sh.kent.mobile.domain.PrivateStores

actual fun privateStores(directory: String): PrivateStores = object : PrivateStores {
    override fun <T : Any> open(serializer: KSerializer<T>): PrivateStore<T> = KeychainStore(serializer)
}

private class KeychainStore<T : Any>(private val serializer: KSerializer<T>) : PrivateStore<T> {
    private suspend fun <R> query(block: MemScope.(CFMutableDictionaryRef) -> R): R = withContext(Dispatchers.Default) {
        memScoped {
            val query = dictionary()
            CFDictionarySetValue(query, kSecClass, kSecClassGenericPassword)
            CFDictionarySetValue(query, kSecAttrService, text("sh.kent.mobile.private"))
            CFDictionarySetValue(query, kSecAttrAccount, text(serializer.storeName()))
            block(query)
        }
    }

    override suspend fun read(): T? = query { query ->
        CFDictionarySetValue(query, kSecReturnData, kCFBooleanTrue)
        val result = alloc<COpaquePointerVar>()
        val status = SecItemCopyMatching(query, result.ptr)
        if (status == errSecItemNotFound) return@query null
        checkStatus(status)
        val data = checkNotNull(result.value)
        defer { CFRelease(data) }
        val size = CFDataGetLength(data.reinterpret()).toInt()
        check(size > 0) { "Empty private Keychain item" }
        val bytes = checkNotNull(CFDataGetBytePtr(data.reinterpret())).readBytes(size)
        Json.decodeFromString(serializer, bytes.decodeToString(throwOnInvalidSequence = true))
    }

    override suspend fun replace(value: T) = query { query ->
        val bytes = Json.encodeToString(serializer, value).encodeToByteArray()
        val data = bytes.usePinned { checkNotNull(CFDataCreate(null, it.addressOf(0).reinterpret(), bytes.size.toLong())) }
        defer { CFRelease(data) }
        val changes = dictionary()
        CFDictionarySetValue(changes, kSecValueData, data)
        val status = SecItemUpdate(query, changes)
        if (status == errSecItemNotFound) {
            CFDictionarySetValue(query, kSecValueData, data)
            CFDictionarySetValue(query, kSecAttrAccessible, kSecAttrAccessibleWhenUnlockedThisDeviceOnly)
            checkStatus(SecItemAdd(query, null))
        } else {
            checkStatus(status)
        }
    }

    override suspend fun remove() = query { query ->
        val status = SecItemDelete(query)
        if (status != errSecItemNotFound) checkStatus(status)
    }
}

private fun MemScope.dictionary(): CFMutableDictionaryRef = checkNotNull(CFDictionaryCreateMutable(null, 0, null, null)).also {
    defer { CFRelease(it) }
}

private fun MemScope.text(value: String): COpaquePointer = checkNotNull(CFStringCreateWithCString(null, value, kCFStringEncodingUTF8)).also {
    defer { CFRelease(it) }
}

private fun checkStatus(status: Int) = check(status == errSecSuccess) { "Keychain operation failed with status $status" }
