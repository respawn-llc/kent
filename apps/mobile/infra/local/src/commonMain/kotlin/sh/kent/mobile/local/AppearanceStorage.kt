package sh.kent.mobile.local

import androidx.datastore.core.DataStore
import androidx.datastore.core.DataStoreFactory
import androidx.datastore.core.okio.OkioSerializer
import androidx.datastore.core.okio.OkioStorage
import dev.zacsweers.metro.AppScope
import dev.zacsweers.metro.BindingContainer
import dev.zacsweers.metro.Provides
import dev.zacsweers.metro.SingleIn
import kotlinx.serialization.json.Json
import okio.BufferedSink
import okio.BufferedSource
import okio.FileSystem
import sh.kent.mobile.domain.Appearance

@BindingContainer
object LocalBindings {
    @Provides
    @SingleIn(AppScope::class)
    fun appearanceStorage(storage: AppStorage): DataStore<Appearance> = DataStoreFactory.create(
        storage = OkioStorage(FileSystem.SYSTEM, AppearanceSerializer) { storage.appearanceFile },
    )
}

private object AppearanceSerializer : OkioSerializer<Appearance> {
    override val defaultValue = Appearance()
    override suspend fun readFrom(source: BufferedSource): Appearance = Json.decodeFromString(source.readUtf8())
    override suspend fun writeTo(t: Appearance, sink: BufferedSink) {
        sink.writeUtf8(Json.encodeToString(t))
    }
}
