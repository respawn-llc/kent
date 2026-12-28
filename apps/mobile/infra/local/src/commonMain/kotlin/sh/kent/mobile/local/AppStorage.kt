package sh.kent.mobile.local

import co.touchlab.kermit.Logger
import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.IO
import kotlinx.coroutines.withContext
import kotlinx.serialization.KSerializer
import kotlinx.serialization.json.Json
import okio.Path
import pro.respawn.flowmvi.savedstate.dsl.FileSaver
import pro.respawn.flowmvi.savedstate.dsl.JsonSaver
import pro.respawn.flowmvi.savedstate.dsl.RecoveringSaver
import pro.respawn.kmmutils.coroutines.SuspendLazyMode
import pro.respawn.kmmutils.coroutines.suspendLazy

internal fun <T> storageLazy(worker: CoroutineDispatcher = Dispatchers.IO, create: suspend () -> T) =
    suspendLazy(SuspendLazyMode.Mutex) { withContext(worker) { create() } }

expect class AppStorage {
    internal suspend fun filesDirectory(): Path
}

suspend fun AppStorage.databasePath(name: String): String = (filesDirectory() / name).toString()

fun <S> AppStorage.saver(serializer: KSerializer<S>, name: String) = RecoveringSaver(
    JsonSaver(Json, serializer, FileSaver { (filesDirectory() / "drafts" / "$name.json").toString() }),
) { cause ->
    Logger.e(cause) { "Could not access the $name draft" }
    null
}
