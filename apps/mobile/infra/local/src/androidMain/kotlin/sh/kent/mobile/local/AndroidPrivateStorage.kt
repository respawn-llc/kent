package sh.kent.mobile.local

import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.util.AtomicFile
import android.util.Log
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
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.emitAll
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.flow.flowOn
import kotlinx.coroutines.withContext
import okio.Path
import okio.buffer
import okio.sink
import okio.source
import sh.kent.mobile.domain.PrivateSettings
import sh.kent.mobile.domain.SettingsManager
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

internal actual fun AppStorage.privateSettings(defaultValue: PrivateSettings): SettingsManager<PrivateSettings> =
    AndroidPrivateSettings(filesDirectory, defaultValue)

private class AndroidPrivateSettings(directory: Path, defaultValue: PrivateSettings) : SettingsManager<PrivateSettings> {
    private val delegate by lazy { DataStoreSettingsManager(privateData(directory, defaultValue)) }
    override val data = flow { emitAll(delegate.data) }.flowOn(Dispatchers.IO)

    override suspend fun update(transform: (PrivateSettings) -> PrivateSettings) = withContext(Dispatchers.IO) {
        delegate.update(transform)
    }
}

private fun privateData(dir: Path, defaultValue: PrivateSettings): DataStore<PrivateSettings> {
    val name = "kent-private-$PrivateSettingsAccount"
    val associated = name.encodeToByteArray()
    val serializer = JsonSettingsSerializer(defaultValue, PrivateSettings.serializer())
    val payload = object : Serializer<PrivateSettings> {
        override val defaultValue = serializer.defaultValue

        override suspend fun readFrom(input: InputStream): PrivateSettings = serializer.readFrom(input.source().buffer())

        override suspend fun writeTo(t: PrivateSettings, output: OutputStream) {
            val sink = output.sink().buffer()
            serializer.writeTo(t, sink)
            sink.emit()
        }
    }
    return DataStoreFactory.create(
        serializer = AeadSerializer(payloadAead((dir / "$name.keyset").toFile(), name, associated), payload, associated),
        corruptionHandler = ReplaceFileCorruptionHandler {
            Log.w("Kent", "Encrypted payload failed integrity or decoding checks; restoring encrypted defaults")
            defaultValue
        },
        produceFile = { (dir / "$name.bin").toFile() },
    )
}

private fun payloadAead(file: File, name: String, aad: ByteArray): Aead {
    AeadConfig.register()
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
