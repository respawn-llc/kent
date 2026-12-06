package sh.kent.mobile

import kotlinx.serialization.builtins.serializer

/** Copy into shared/commonMain on the disposable checkout. Invoke from the root's LaunchedEffect. */
internal suspend fun privateFixture(graph: AppGraph, action: PrivateFixtureAction): String? {
    val store = graph.privateData.open(String.serializer())
    when (action) {
        PrivateFixtureAction.Read -> Unit
        PrivateFixtureAction.Write -> store.replace("fixture-one")
        PrivateFixtureAction.Replace -> store.replace("fixture-two")
        PrivateFixtureAction.Remove -> store.remove()
    }
    return store.read()
}

internal enum class PrivateFixtureAction { Read, Write, Replace, Remove }
