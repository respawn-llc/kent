package sh.kent.mobile.local

import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.util.AtomicFile
import android.util.Log
import androidx.datastore.core.CorruptionException
import androidx.datastore.core.DataStore
import androidx.datastore.core.DataStoreFactory
import androidx.datastore.core.Serializer
import androidx.datastore.core.handlers.ReplaceFileCorruptionHandler
import androidx.datastore.tink.AeadSerializer
import com.google.crypto.tink.Aead
import com.google.crypto.tink.KeysetHandle
import com.google.crypto.tink.RegistryConfiguration
import com.google.crypto.tink.TinkProtoKeysetFormat
import com.google.crypto.tink.aead.AeadConfig
import com.google.crypto.tink.aead.PredefinedAeadParameters
import com.google.crypto.tink.integration.android.AndroidKeystoreKmsClient
import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.withContext
import kotlinx.serialization.KSerializer
import kotlinx.serialization.SerializationException
import kotlinx.serialization.builtins.nullable
import kotlinx.serialization.json.Json
import sh.kent.mobile.domain.PrivateItem
import sh.kent.mobile.domain.PrivateStore
import sh.kent.mobile.domain.PrivateStores
import java.io.File
import java.io.IOException
import java.io.InputStream
import java.io.OutputStream
import java.nio.file.Files
import java.nio.file.NoSuchFileException
import java.security.GeneralSecurityException
import java.security.KeyStore
import java.security.ProviderException
import javax.crypto.KeyGenerator

actual fun privateStores(directory: String): PrivateStores = AndroidStores(directory)

private class AndroidStores(private val directory: String, private val io: CoroutineDispatcher = Dispatchers.IO) : PrivateStores {
    private data class Binding<T : Any>(val item: PrivateItem<T>, val store: PrivateStore<T>)
    private val bindings = mutableMapOf<String, Binding<*>>()

    override fun <T : Any> open(item: PrivateItem<T>): PrivateStore<T> = synchronized(bindings) {
        val binding = bindings.getOrPut(item.name) { Binding(item, create(item)) }
        require(binding.item.serializer === item.serializer) { "Conflicting codec for private item ${item.name}" }
        // The identical invariant KSerializer<T> witnesses the type of this binding.
        binding.store as PrivateStore<T>
    }

    private fun <T : Any> create(item: PrivateItem<T>): PrivateStore<T> = object : PrivateStore<T> {
        private val data by lazy { privateData(File(directory), "kent-private-${item.name}", item.serializer) }
        override suspend fun read(): T? = withContext(io) {
            data.data.first()
        }
        override suspend fun replace(value: T) {
            withContext(io) { data.updateData { value } }
        }
        override suspend fun remove() {
            withContext(io) { data.updateData { null } }
        }
    }
}

private fun <T : Any> privateData(dir: File, name: String, serializer: KSerializer<T>): DataStore<T?> {
    val associated = name.encodeToByteArray()
    val encrypted = AeadSerializer(payloadAead(dir, name, associated), JsonPayload(serializer), associated)
    return DataStoreFactory.create(
        serializer = encrypted,
        corruptionHandler = ReplaceFileCorruptionHandler {
            Log.w("Kent", "Encrypted payload failed integrity or decoding checks; restoring encrypted defaults")
            null
        },
        produceFile = { File(dir, "$name.bin") },
    )
}

private class JsonPayload<T : Any>(serializer: KSerializer<T>) : Serializer<T?> {
    private val codec = serializer.nullable
    override val defaultValue: T? = null
    override suspend fun readFrom(input: InputStream): T? = try {
        val text = input.readBytes().decodeToString(throwOnInvalidSequence = true)
        Json.decodeFromString(codec, text)
    } catch (e: SerializationException) {
        throw CorruptionException("Invalid private data", e)
    } catch (e: CharacterCodingException) {
        throw CorruptionException("Invalid private data encoding", e)
    }
    override suspend fun writeTo(t: T?, output: OutputStream) = output.write(Json.encodeToString(codec, t).encodeToByteArray())
}

private fun payloadAead(dir: File, name: String, aad: ByteArray): Aead {
    AeadConfig.register()
    val file = File(dir, "$name.keyset")
    val existing = try {
        Files.readAllBytes(file.toPath())
    } catch (_: NoSuchFileException) {
        null
    }
    val keystore = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
    if (!keystore.containsAlias(name)) {
        check(existing == null) { "Keystore key for existing private data is unavailable" }
        try {
            createMasterKey(name, true)
        } catch (_: GeneralSecurityException) {
            createMasterKey(name, false)
        } catch (_: ProviderException) {
            createMasterKey(name, false)
        }
    }
    val master = AndroidKeystoreKmsClient().getAead("android-keystore://$name")
    val keys = if (existing != null) {
        TinkProtoKeysetFormat.parseEncryptedKeyset(existing, master, aad)
    } else {
        KeysetHandle.generateNew(PredefinedAeadParameters.AES256_GCM).also { handle ->
            val bytes = TinkProtoKeysetFormat.serializeEncryptedKeyset(handle, master, aad)
            val atomic = AtomicFile(file)
            val output = atomic.startWrite()
            try {
                output.write(bytes)
                atomic.finishWrite(output)
            } catch (e: IOException) {
                atomic.failWrite(output)
                throw e
            }
        }
    }
    return keys.getPrimitive(RegistryConfiguration.get(), Aead::class.java)
}

private fun createMasterKey(name: String, strongBox: Boolean) {
    val spec = KeyGenParameterSpec.Builder(name, KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT)
        .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
        .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
        .setIsStrongBoxBacked(strongBox)
        .build()
    KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore").apply { init(spec) }.generateKey()
}
