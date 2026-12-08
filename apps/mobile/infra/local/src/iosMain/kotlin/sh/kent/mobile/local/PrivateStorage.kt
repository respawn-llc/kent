@file:OptIn(kotlinx.cinterop.ExperimentalForeignApi::class)

package sh.kent.mobile.local

import androidx.datastore.core.CorruptionException
import co.touchlab.kermit.Logger
import kotlinx.cinterop.COpaquePointer
import kotlinx.cinterop.COpaquePointerVar
import kotlinx.cinterop.MemScope
import kotlinx.cinterop.addressOf
import kotlinx.cinterop.alloc
import kotlinx.cinterop.memScoped
import kotlinx.cinterop.ptr
import kotlinx.cinterop.reinterpret
import kotlinx.cinterop.usePinned
import kotlinx.cinterop.value
import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.emitAll
import kotlinx.coroutines.flow.filterNotNull
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import okio.Buffer
import okio.Sink
import okio.Source
import okio.Timeout
import okio.buffer
import platform.CoreFoundation.CFDataAppendBytes
import platform.CoreFoundation.CFDataCreateMutable
import platform.CoreFoundation.CFDataGetBytes
import platform.CoreFoundation.CFDataGetLength
import platform.CoreFoundation.CFDataRef
import platform.CoreFoundation.CFDictionaryCreateMutable
import platform.CoreFoundation.CFDictionarySetValue
import platform.CoreFoundation.CFMutableDataRef
import platform.CoreFoundation.CFMutableDictionaryRef
import platform.CoreFoundation.CFRangeMake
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
import pro.respawn.apiresult.ApiResult
import pro.respawn.apiresult.orElse
import sh.kent.mobile.domain.PrivateSettings
import sh.kent.mobile.domain.SettingsManager
import sh.kent.mobile.domain.SettingsStorageFailure

internal actual fun AppStorage.privateSettings(defaultValue: PrivateSettings): SettingsManager<PrivateSettings> =
    KeychainSettings(privateSettingsService, JsonSettingsSerializer(defaultValue, PrivateSettings.serializer()))

private class KeychainSettings(
    private val service: String,
    private val serializer: JsonSettingsSerializer<PrivateSettings>,
    private val worker: CoroutineDispatcher = Dispatchers.Default,
) : SettingsManager<PrivateSettings> {
    private val mutex = Mutex()
    private val state = MutableStateFlow<PrivateSettings?>(null)

    override val data = flow {
        withContext(worker) {
            mutex.withLock { load() }
        }
        emitAll(state.filterNotNull())
    }

    override suspend fun update(transform: (PrivateSettings) -> PrivateSettings) = withContext(worker) {
        mutex.withLock {
            val current = load()
            val next = transform(current)
            if (next != current) {
                write(next)
                state.value = next
            }
        }
    }

    // Called under the same lock that owns updates to the Keychain item.
    private suspend fun load(): PrivateSettings = state.value ?: read().also { state.value = it }

    private inline fun <R> query(block: MemScope.(CFMutableDictionaryRef) -> R): R = memScoped {
        val query = dictionary()
        CFDictionarySetValue(query, kSecClass, kSecClassGenericPassword)
        CFDictionarySetValue(query, kSecAttrService, text(service))
        CFDictionarySetValue(query, kSecAttrAccount, text(PrivateSettingsAccount))
        block(query)
    }

    private suspend fun read(): PrivateSettings = query { query ->
        CFDictionarySetValue(query, kSecReturnData, kCFBooleanTrue)
        val result = alloc<COpaquePointerVar>().apply { value = null }
        val status = SecItemCopyMatching(query, result.ptr)
        val data = result.value?.also { defer { CFRelease(it) } }
        if (status == errSecItemNotFound) return@query serializer.defaultValue
        checkStatus(status, "read")
        val source = KeychainDataSource(checkNotNull(data).reinterpret()).buffer()
        ApiResult { serializer.readFrom(source) }.orElse { cause ->
            if (cause !is CorruptionException) throw cause
            Logger.w { "Private settings Keychain item has invalid data" }
            throw SettingsStorageFailure(CorruptionException("Invalid private settings Keychain data"))
        }
    }

    private suspend fun write(value: PrivateSettings) = query { query ->
        val data = checkNotNull(CFDataCreateMutable(null, 0))
        defer { CFRelease(data) }
        val sink = KeychainDataSink(data).buffer()
        serializer.writeTo(value, sink)
        sink.emit()
        val changes = dictionary()
        CFDictionarySetValue(changes, kSecValueData, data)
        val status = SecItemUpdate(query, changes)
        if (status == errSecItemNotFound) {
            CFDictionarySetValue(query, kSecValueData, data)
            CFDictionarySetValue(query, kSecAttrAccessible, kSecAttrAccessibleWhenUnlockedThisDeviceOnly)
            checkStatus(SecItemAdd(query, null), "add")
        } else {
            checkStatus(status, "update")
        }
    }
}

private const val CopyBufferSize = 8192

private class KeychainDataSource(private val data: CFDataRef) : Source {
    private val bytes = ByteArray(CopyBufferSize)
    private val size = CFDataGetLength(data)
    private var offset = 0L

    override fun read(sink: Buffer, byteCount: Long): Long {
        if (byteCount == 0L) return 0L
        if (offset == size) return -1L
        val length = minOf(byteCount, size - offset, bytes.size.toLong())
        bytes.usePinned { CFDataGetBytes(data, CFRangeMake(offset, length), it.addressOf(0).reinterpret()) }
        sink.write(bytes, 0, length.toInt())
        offset += length
        return length
    }

    override fun timeout(): Timeout = Timeout.NONE
    override fun close() = Unit
}

private class KeychainDataSink(private val data: CFMutableDataRef) : Sink {
    private val bytes = ByteArray(CopyBufferSize)

    override fun write(source: Buffer, byteCount: Long) {
        var remaining = byteCount
        while (remaining > 0) {
            val length = minOf(remaining, bytes.size.toLong()).toInt()
            val count = source.read(bytes, 0, length)
            check(count > 0)
            bytes.usePinned { CFDataAppendBytes(data, it.addressOf(0).reinterpret(), count.toLong()) }
            remaining -= count
        }
    }

    override fun timeout(): Timeout = Timeout.NONE
    override fun flush() = Unit
    override fun close() = Unit
}

private fun MemScope.dictionary(): CFMutableDictionaryRef = checkNotNull(CFDictionaryCreateMutable(null, 0, null, null)).also {
    defer { CFRelease(it) }
}

private fun MemScope.text(value: String): COpaquePointer = checkNotNull(CFStringCreateWithCString(null, value, kCFStringEncodingUTF8)).also {
    defer { CFRelease(it) }
}

private fun checkStatus(status: Int, operation: String) {
    if (status == errSecSuccess) return
    val message = "Private settings Keychain $operation failed (OSStatus $status)"
    Logger.w { message }
    throw SettingsStorageFailure(IllegalStateException(message))
}
