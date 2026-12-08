package sh.kent.mobile.domain

import kotlinx.serialization.KSerializer

interface PrivateStore<T : Any> {
    suspend fun read(): T?
    suspend fun replace(value: T)
    suspend fun remove()
}

interface PrivateStores {
    fun <T : Any> open(item: PrivateItem<T>): PrivateStore<T>
}

data class PrivateItem<T : Any>(val name: String, val serializer: KSerializer<T>) {
    init {
        require(name.isNotBlank() && name.all { it.isLetterOrDigit() || it == '.' || it == '_' || it == '-' })
    }
}
