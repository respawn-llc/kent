package sh.kent.mobile.local

import kotlinx.serialization.KSerializer
import sh.kent.mobile.domain.PrivateStores

fun <T : Any> KSerializer<T>.storeName(): String = descriptor.serialName.also { name ->
    require(name.isNotBlank() && name.all { it.isLetterOrDigit() || it == '.' || it == '_' || it == '-' })
}

expect fun privateStores(directory: String): PrivateStores
