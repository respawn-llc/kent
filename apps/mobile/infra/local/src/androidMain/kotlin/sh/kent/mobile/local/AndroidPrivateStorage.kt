package sh.kent.mobile.local

import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.util.AtomicFile
import androidx.datastore.core.DataStore
import androidx.datastore.core.DataStoreFactory
import androidx.datastore.core.Serializer
import androidx.datastore.core.handlers.ReplaceFileCorruptionHandler
import androidx.datastore.tink.AeadSerializer
import co.touchlab.kermit.Logger
import com.google.crypto.tink.Aead
import com.google.crypto.tink.KeysetHandle
import com.google.crypto.tink.RegistryConfiguration
import com.google.crypto.tink.TinkProtoKeysetFormat
import com.google.crypto.tink.aead.AeadConfig
import com.google.crypto.tink.aead.PredefinedAeadParameters
import com.google.crypto.tink.integration.android.AndroidKeystoreKmsClient
import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.emitAll
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.flow.flowOn
import kotlinx.coroutines.withContext
import okio.Path
import okio.buffer
import okio.sink
import okio.source
import pro.respawn.apiresult.ApiResult
import pro.respawn.apiresult.orElse
import sh.kent.mobile.domain.PrivateSettings
import sh.kent.mobile.domain.SettingsManager
import sh.kent.mobile.domain.SettingsStorageFailure
import java.io.File
import java.io.FileNotFoundException
import java.io.InputStream
import java.io.OutputStream
import java.security.GeneralSecurityException
import java.security.KeyStore
import java.security.ProviderException
import javax.crypto.KeyGenerator

internal actual fun AppStorage.privateSettings(defaultValue: PrivateSettings): SettingsManager<PrivateSettings> =
    AndroidPrivateSettings(filesDirectory, defaultValue)

private class AndroidPrivateSettings(directory: Path, defaultValue: PrivateSettings, private val worker: CoroutineDispatcher = Dispatchers.IO) :
    SettingsManager<PrivateSettings> {
    private val delegate by lazy { DataStoreSettingsManager(privateData(directory, defaultValue)) }
    override val data = flow { emitAll(delegate.data) }.flowOn(worker)

    override suspend fun update(transform: (PrivateSettings) -> PrivateSettings) = withContext(worker) {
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
    val ciphertext = (dir / "$name.bin").toFile()
    return DataStoreFactory.create(
        serializer = AeadSerializer(payloadAead((dir / "$name.keyset").toFile(), ciphertext, name, associated), payload, associated),
        corruptionHandler = ReplaceFileCorruptionHandler {
            Logger.w { "Encrypted payload failed integrity or decoding checks; restoring encrypted defaults" }
            defaultValue
        },
        produceFile = { ciphertext },
    )
}

private fun payloadAead(file: File, ciphertext: File, name: String, aad: ByteArray): Aead {
    AeadConfig.register()
    val atomic = AtomicFile(file)
    val existing = ApiResult { atomic.openRead().use { it.readBytes() } }.orElse { cause ->
        if (cause !is FileNotFoundException || file.exists() || ciphertext.exists()) throw SettingsStorageFailure(cause)
        null
    }
    val keystore = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
    if (!keystore.containsAlias(name)) {
        if (existing != null) throw SettingsStorageFailure(GeneralSecurityException("Private storage key unavailable"))
        ApiResult { createMasterKey(name, true) }.orElse { cause ->
            if (cause !is GeneralSecurityException && cause !is ProviderException) throw cause
            createMasterKey(name, false)
        }
    }
    val master = AndroidKeystoreKmsClient().getAead("android-keystore://$name")
    val keys = if (existing != null) {
        TinkProtoKeysetFormat.parseEncryptedKeyset(existing, master, aad)
    } else {
        KeysetHandle.generateNew(PredefinedAeadParameters.AES256_GCM).also { handle ->
            val bytes = TinkProtoKeysetFormat.serializeEncryptedKeyset(handle, master, aad)
            val output = atomic.startWrite()
            ApiResult {
                output.write(bytes)
                atomic.finishWrite(output)
            }.orElse { cause ->
                atomic.failWrite(output)
                throw cause
            }
        }
    }
    return keys.getPrimitive(RegistryConfiguration.get(), Aead::class.java)
}

private const val MasterKeySizeBits = 256

private fun createMasterKey(name: String, strongBox: Boolean) {
    val spec = KeyGenParameterSpec.Builder(name, KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT)
        .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
        .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
        .setKeySize(MasterKeySizeBits)
        .setIsStrongBoxBacked(strongBox)
        .build()
    KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore").apply { init(spec) }.generateKey()
}
