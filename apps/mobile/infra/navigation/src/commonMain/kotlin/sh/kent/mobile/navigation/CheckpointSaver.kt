package sh.kent.mobile.navigation

import com.arkivanov.essenty.lifecycle.doOnDestroy
import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.withContext
import kotlinx.serialization.KSerializer
import pro.respawn.flowmvi.savedstate.api.Saver
import pro.respawn.flowmvi.savedstate.dsl.Saver

fun <T : Any> NavigationComponent.checkpointSaver(
    key: String,
    serializer: KSerializer<T>,
    dispatcher: CoroutineDispatcher = Dispatchers.Main.immediate,
): Saver<T> {
    val latest = MutableStateFlow<T?>(null)
    stateKeeper.register(key, serializer) { latest.value }
    lifecycle.doOnDestroy { stateKeeper.unregister(key) }
    return Saver(
        save = { latest.value = it },
        restore = {
            withContext(dispatcher) {
                stateKeeper.consume(key, serializer)?.also { latest.value = it }
            }
        },
    )
}
