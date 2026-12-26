package sh.kent.mobile.local

import co.touchlab.kermit.Logger
import kotlinx.serialization.KSerializer
import kotlinx.serialization.json.Json
import okio.Path
import pro.respawn.flowmvi.savedstate.dsl.FileSaver
import pro.respawn.flowmvi.savedstate.dsl.JsonSaver
import pro.respawn.flowmvi.savedstate.dsl.RecoveringSaver

expect class AppStorage {
    internal val filesDirectory: Path
}

fun AppStorage.databasePath(name: String): String = (filesDirectory / name).toString()

fun <S> AppStorage.saver(serializer: KSerializer<S>, name: String) = RecoveringSaver(
    JsonSaver(Json, serializer, FileSaver { (filesDirectory / "drafts" / "$name.json").toString() }),
) { cause ->
    Logger.e(cause) { "Could not access the $name draft" }
    null
}
