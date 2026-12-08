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
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.emitAll
import kotlinx.coroutines.flow.filterNotNull
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import okio.Buffer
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
import sh.kent.mobile.domain.PrivateSettings
import sh.kent.mobile.domain.SettingsManager

internal actual fun AppStorage.privateSettings(defaultValue: PrivateSettings): SettingsManager<PrivateSettings> =
    KeychainSettings(privateSettingsService, JsonSettingsSerializer(defaultValue, PrivateSettings.serializer()))

private class KeychainSettings(
    private val service: String,
    private val serializer: JsonSettingsSerializer<PrivateSettings>,
) : SettingsManager<PrivateSettings> {
    private val mutex = Mutex()
    private val state = MutableStateFlow<PrivateSettings?>(null)

    override val data = flow {
        withContext(Dispatchers.Default) {
            mutex.withLock { load() }
        }
        emitAll(state.filterNotNull())
    }

    override suspend fun update(transform: (PrivateSettings) -> PrivateSettings) = withContext(Dispatchers.Default) {
        mutex.withLock {
            val current = load()
            val next = transform(current)
            if (next != current) {
                val buffer = Buffer()
                serializer.writeTo(next, buffer)
                write(buffer.readByteArray())
                state.value = next
            }
        }
    }

    // Called under the same lock that owns updates to the Keychain item.
    private suspend fun load(): PrivateSettings = state.value ?: run {
        val bytes = read()
        val value = if (bytes == null) serializer.defaultValue else serializer.readFrom(Buffer().write(bytes))
        value.also { state.value = it }
    }

    private fun <R> query(block: MemScope.(CFMutableDictionaryRef) -> R): R = memScoped {
        val query = dictionary()
        CFDictionarySetValue(query, kSecClass, kSecClassGenericPassword)
        CFDictionarySetValue(query, kSecAttrService, text(service))
        CFDictionarySetValue(query, kSecAttrAccount, text(PrivateSettingsAccount))
        block(query)
    }

    private fun read(): ByteArray? = query { query ->
        CFDictionarySetValue(query, kSecReturnData, kCFBooleanTrue)
        val result = alloc<COpaquePointerVar>()
        val status = SecItemCopyMatching(query, result.ptr)
        if (status == errSecItemNotFound) return@query null
        checkStatus(status)
        val data = checkNotNull(result.value)
        defer { CFRelease(data) }
        val size = CFDataGetLength(data.reinterpret()).toInt()
        check(size > 0) { "Empty private Keychain item" }
        checkNotNull(CFDataGetBytePtr(data.reinterpret())).readBytes(size)
    }

    private fun write(bytes: ByteArray) = query { query ->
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
}

private fun MemScope.dictionary(): CFMutableDictionaryRef = checkNotNull(CFDictionaryCreateMutable(null, 0, null, null)).also {
    defer { CFRelease(it) }
}

private fun MemScope.text(value: String): COpaquePointer = checkNotNull(CFStringCreateWithCString(null, value, kCFStringEncodingUTF8)).also {
    defer { CFRelease(it) }
}

private fun checkStatus(status: Int) = check(status == errSecSuccess) { "Keychain operation failed with status $status" }
