package sh.kent.mobile.local

import sh.kent.mobile.domain.PrivateItem
import sh.kent.mobile.domain.PrivateStore
import sh.kent.mobile.domain.PrivateStores
import kotlin.concurrent.atomics.AtomicReference
import kotlin.concurrent.atomics.ExperimentalAtomicApi

expect fun privateStores(directory: String): PrivateStores

@OptIn(ExperimentalAtomicApi::class)
internal abstract class ItemBindings : PrivateStores {
    private data class Binding<T : Any>(val item: PrivateItem<T>, val store: PrivateStore<T>)
    private val items = AtomicReference(emptyMap<String, Binding<*>>())

    protected abstract fun <T : Any> create(item: PrivateItem<T>): PrivateStore<T>

    final override fun <T : Any> open(item: PrivateItem<T>): PrivateStore<T> {
        while (true) {
            val current = items.load()
            val existing = current[item.name]
            if (existing != null) {
                require(existing.item.serializer === item.serializer) { "Conflicting codec for private item ${item.name}" }
                // An identical invariant serializer witnesses the payload type.
                return existing.store as PrivateStore<T>
            }
            val fresh = Binding(item, create(item))
            if (items.compareAndSet(current, current + (item.name to fresh))) return fresh.store
        }
    }
}
