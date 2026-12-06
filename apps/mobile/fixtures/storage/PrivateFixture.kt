package sh.kent.mobile

import kotlinx.serialization.builtins.serializer
import sh.kent.mobile.domain.PrivateItem
import sh.kent.mobile.domain.PrivateStore

internal fun AppGraph.privateFixtureStore() = privateData.open(PrivateItem("qa.private", String.serializer()))

/** Copy into shared/commonMain on the disposable checkout. Invoke from the root's LaunchedEffect. */
internal suspend fun privateFixture(store: PrivateStore<String>, action: PrivateFixtureAction): String? {
    when (action) {
        PrivateFixtureAction.Read -> Unit
        PrivateFixtureAction.Write -> store.replace("fixture-one")
        PrivateFixtureAction.Replace -> store.replace("fixture-two")
        PrivateFixtureAction.Remove -> store.remove()
    }
    return store.read()
}

internal enum class PrivateFixtureAction { Read, Write, Replace, Remove }
