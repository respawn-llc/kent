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
import okio.EOFException
import pro.respawn.apiresult.ApiResult
import pro.respawn.apiresult.mapError
import pro.respawn.apiresult.orThrow

@OptIn(ExperimentalSerializationApi::class)
internal class JsonSettingsSerializer<T>(override val defaultValue: T, private val serializer: KSerializer<T>) : OkioSerializer<T> {
    override suspend fun readFrom(source: BufferedSource): T = ApiResult {
        Json.decodeFromBufferedSource(serializer, source)
    }.mapError<SerializationException, _>(::invalidSettings)
        .mapError<EOFException, _>(::invalidSettings)
        .orThrow()

    override suspend fun writeTo(t: T, sink: BufferedSink) = Json.encodeToBufferedSink(serializer, t, sink)
}

private fun invalidSettings(cause: Exception) = CorruptionException("Invalid settings data", cause)
