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
import kotlinx.coroutines.withContext
import okio.Path
import okio.buffer
import okio.sink
import okio.source
import pro.respawn.apiresult.ApiResult
import pro.respawn.apiresult.flatMap
import pro.respawn.apiresult.mapError
import pro.respawn.apiresult.orThrow
import pro.respawn.apiresult.recover
import pro.respawn.apiresult.recoverIf
import sh.kent.mobile.domain.settings.PrivateSettings
import sh.kent.mobile.domain.settings.SettingsManager
import sh.kent.mobile.domain.settings.SettingsStorageFailure
import java.io.File
import java.io.FileNotFoundException
import java.io.IOException
import java.io.InputStream
import java.io.OutputStream
import java.nio.file.Files
import java.security.GeneralSecurityException
import java.security.KeyStore
import java.security.ProviderException
import javax.crypto.KeyGenerator

internal actual fun AppStorage.privateSettings(defaultValue: PrivateSettings): SettingsManager<PrivateSettings> = AndroidPrivateSettings(this, defaultValue)

private class AndroidPrivateSettings(storage: AppStorage, defaultValue: PrivateSettings, private val keyDispatcher: CoroutineDispatcher = Dispatchers.IO) :
    SettingsManager<PrivateSettings> {
    private val delegate = lazy { DataStoreSettingsManager(privateData(storage.filesDirectory, defaultValue)) }
    override val data = flow { emitAll(store().data) }

    override suspend fun update(transform: (PrivateSettings) -> PrivateSettings) = store().update(transform)

    private suspend fun store() = if (delegate.isInitialized()) delegate.value else withContext(keyDispatcher) { delegate.value }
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
    val aead = payloadAead((dir / "$name.keyset").toFile(), ciphertext, name, associated).orThrow()
    val encrypted = AeadSerializer(aead, payload, associated)
    return DataStoreFactory.create(
        serializer = object : Serializer<PrivateSettings> by encrypted {
            override suspend fun readFrom(input: InputStream): PrivateSettings = ApiResult {
                encrypted.readFrom(input)
            }.mapProviderFailures().orThrow()

            override suspend fun writeTo(t: PrivateSettings, output: OutputStream) = ApiResult {
                encrypted.writeTo(t, output)
            }.mapProviderFailures().orThrow()
        },
        corruptionHandler = ReplaceFileCorruptionHandler {
            Logger.w { "Encrypted payload failed integrity or decoding checks; restoring encrypted defaults" }
            defaultValue
        },
        produceFile = { ciphertext },
    )
}

private fun payloadAead(file: File, ciphertext: File, name: String, aad: ByteArray): ApiResult<Aead> {
    val keyset = AtomicFile(file)
    return readKeyset(keyset, ciphertext).flatMap { existing ->
        masterAead(name, hasKeyset = existing != null).flatMap { master ->
            ApiResult {
                val keys = if (existing != null) {
                    TinkProtoKeysetFormat.parseEncryptedKeyset(existing, master, aad)
                } else {
                    KeysetHandle.generateNew(PredefinedAeadParameters.AES256_GCM).also { handle ->
                        writeKeyset(keyset, TinkProtoKeysetFormat.serializeEncryptedKeyset(handle, master, aad))
                    }
                }
                keys.getPrimitive(RegistryConfiguration.get(), Aead::class.java)
            }
        }
    }
        .mapError<IOException, _>(::SettingsStorageFailure)
        .mapProviderFailures()
}

private fun <T> ApiResult<T>.mapProviderFailures(): ApiResult<T> = this
    .mapError<GeneralSecurityException, _>(::SettingsStorageFailure)
    .mapError<ProviderException, _>(::SettingsStorageFailure)
    .mapError<SecurityException, _>(::SettingsStorageFailure)

private fun readKeyset(keyset: AtomicFile, ciphertext: File): ApiResult<ByteArray?> =
    ApiResult<ByteArray?> { keyset.openRead().use { it.readBytes() } }.recover<FileNotFoundException, _> { failure ->
        ApiResult {
            if (!Files.notExists(keyset.baseFile.toPath()) || !Files.notExists(ciphertext.toPath())) throw failure
            null
        }
    }

private fun masterAead(name: String, hasKeyset: Boolean): ApiResult<Aead> = ApiResult {
    AeadConfig.register()
    KeyStore.getInstance("AndroidKeyStore").apply { load(null) }.containsAlias(name)
}.flatMap { keyExists ->
    when {
        keyExists -> ApiResult()
        hasKeyset -> ApiResult.Error(GeneralSecurityException("Private storage key unavailable"))
        else -> ApiResult { createMasterKey(name, true) }
            .recoverIf({ it is GeneralSecurityException || it is ProviderException }) {
                ApiResult { createMasterKey(name, false) }
            }
    }
}.flatMap { ApiResult { AndroidKeystoreKmsClient().getAead("android-keystore://$name") } }

private fun writeKeyset(keyset: AtomicFile, bytes: ByteArray) {
    val output = keyset.startWrite()
    var committed = false
    try {
        output.write(bytes)
        // AtomicFile logs sync and rename failures instead of throwing them.
        output.fd.sync()
        keyset.finishWrite(output)
        if (!Files.isRegularFile(keyset.baseFile.toPath())) throw IOException("Could not commit the private settings keyset")
        committed = true
    } finally {
        if (!committed) keyset.failWrite(output)
    }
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
