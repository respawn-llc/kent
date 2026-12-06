package sh.kent.mobile.local

import androidx.datastore.core.DataStore
import androidx.datastore.core.DataStoreFactory
import androidx.datastore.core.okio.OkioSerializer
import androidx.datastore.core.okio.OkioStorage
import kotlinx.serialization.json.Json
import okio.BufferedSink
import okio.BufferedSource
import okio.FileSystem
import okio.Path.Companion.toPath
import sh.kent.mobile.domain.Appearance

fun appearanceStorage(directory: String): DataStore<Appearance> = DataStoreFactory.create(
    storage = OkioStorage(FileSystem.SYSTEM, AppearanceSerializer) { directory.toPath() / "appearance.json" },
)

private object AppearanceSerializer : OkioSerializer<Appearance> {
    override val defaultValue = Appearance()
    override suspend fun readFrom(source: BufferedSource): Appearance = Json.decodeFromString(source.readUtf8())
    override suspend fun writeTo(t: Appearance, sink: BufferedSink) {
        sink.writeUtf8(Json.encodeToString(t))
    }
}
