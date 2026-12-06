package sh.kent.mobile.domain

import kotlinx.serialization.KSerializer

interface PrivateStore<T : Any> {
    suspend fun read(): T?
    suspend fun replace(value: T)
    suspend fun remove()
}

interface PrivateStores {
    fun <T : Any> open(serializer: KSerializer<T>): PrivateStore<T>
}
