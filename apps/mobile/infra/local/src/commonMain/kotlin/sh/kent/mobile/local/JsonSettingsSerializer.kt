package sh.kent.mobile.local

import androidx.datastore.core.CorruptionException
import androidx.datastore.core.okio.OkioSerializer
import kotlinx.serialization.ExperimentalSerializationApi
import kotlinx.serialization.KSerializer
import kotlinx.serialization.SerializationException
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.okio.decodeFromBufferedSource
import kotlinx.serialization.json.okio.encodeToBufferedSink
import okio.BufferedSink
import okio.BufferedSource

@OptIn(ExperimentalSerializationApi::class)
internal class JsonSettingsSerializer<T>(
    override val defaultValue: T,
    private val serializer: KSerializer<T>,
) : OkioSerializer<T> {
    override suspend fun readFrom(source: BufferedSource): T = try {
        Json.decodeFromBufferedSource(serializer, source)
    } catch (cause: SerializationException) {
        throw CorruptionException("Invalid settings data", cause)
    }

    override suspend fun writeTo(t: T, sink: BufferedSink) {
        Json.encodeToBufferedSink(serializer, t, sink)
    }
}
