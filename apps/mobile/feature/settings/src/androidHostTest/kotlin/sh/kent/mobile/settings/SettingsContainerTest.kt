package sh.kent.mobile.settings

import io.kotest.core.spec.style.FreeSpec
import io.kotest.matchers.shouldBe
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.flowOf
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.withTimeout
import kotlinx.serialization.json.Json
import pro.respawn.apiresult.ApiResult
import pro.respawn.flowmvi.api.Provider
import pro.respawn.flowmvi.savedstate.api.Saver
import pro.respawn.flowmvi.savedstate.dsl.JsonSaver
import pro.respawn.flowmvi.savedstate.dsl.NoOpSaver
import pro.respawn.flowmvi.savedstate.dsl.Saver
import pro.respawn.kmmutils.inputforms.Input
import sh.kent.mobile.arch.BuildFlags
import sh.kent.mobile.domain.AddressParser
import sh.kent.mobile.domain.Endpoint
import sh.kent.mobile.domain.PeerIdentity
import sh.kent.mobile.domain.WebSocketTransport
import sh.kent.mobile.domain.repo.ConnectionRepository
import sh.kent.mobile.domain.settings.SettingsManager
import sh.kent.mobile.domain.settings.UISettings
import kotlin.time.Duration.Companion.seconds

class SettingsContainerTest :
    FreeSpec({
        "an unsupported address is kept exactly as entered after reopening Settings" {
            withTimeout(5.seconds) {
                val text = "  wss://example-user:example-password@kent.local/rp  "
                val saved = MutableStateFlow<String?>(null)
                val saver = JsonSaver(Json, SettingsState.serializer(), Saver({ saved.value = it }, { saved.value }))
                val parser = AddressParser { error("Opening Settings and editing the draft must not parse") }
                val repository = ConnectionRepository { error("Opening Settings must not connect") }

                openSettings(saver, repository, parser) { settings ->
                    settings.emit(SettingsIntent.AddressEdited(text))
                    val edited = settings.states.first { it.address.value == text }
                    (edited.address is Input.Invalid) shouldBe false
                    edited.connection shouldBe ConnectionStatus.Idle
                    saved.first { it != null && Json.decodeFromString(SettingsState.serializer(), it).address.value == text }
                }

                openSettings(saver, repository, parser) { settings ->
                    settings.states.value.address.value shouldBe text
                    settings.states.value.connection shouldBe ConnectionStatus.Idle
                }
            }
        }

        "Connect shows a field error for a rejected address and accepts the corrected draft" {
            withTimeout(5.seconds) {
                val rejected = "  wss://example-user:example-password@kent.local/rpc  "
                val corrected = "  wss://kent.local/rpc  "
                val endpoint = Endpoint("kent.local", null, WebSocketTransport.Encrypted)
                val peer = PeerIdentity("test-server", "1")
                val attempts = MutableStateFlow<List<Endpoint>>(emptyList())
                val parser = AddressParser { if (it == corrected) endpoint else null }
                val repository = ConnectionRepository { target ->
                    attempts.update { it + target }
                    ApiResult.Success(peer)
                }

                openSettings(NoOpSaver(), repository, parser) { settings ->
                    settings.emit(SettingsIntent.AddressEdited(rejected))
                    settings.emit(SettingsIntent.ConnectClicked)
                    val invalid = settings.states.first { it.address is Input.Invalid }
                    invalid.address.value shouldBe rejected
                    invalid.connection shouldBe ConnectionStatus.Idle
                    attempts.value shouldBe emptyList()

                    settings.emit(SettingsIntent.AddressEdited(corrected))
                    val edited = settings.states.first { it.address.value == corrected }
                    (edited.address is Input.Invalid) shouldBe false
                    edited.connection shouldBe ConnectionStatus.Idle

                    settings.emit(SettingsIntent.ConnectClicked)
                    settings.states.first { it.connection is ConnectionStatus.Connected }.connection shouldBe ConnectionStatus.Connected(peer.version)
                    attempts.value shouldBe listOf(endpoint)
                }
            }
        }
    })

private suspend fun openSettings(
    saver: Saver<SettingsState>,
    repository: ConnectionRepository,
    parser: AddressParser,
    use: suspend (Provider<SettingsState, SettingsIntent, Nothing>) -> Unit,
) = coroutineScope {
    val preferences = object : SettingsManager<UISettings> {
        override val data = flowOf(UISettings())
        override suspend fun update(transform: (UISettings) -> UISettings) = error("Unexpected appearance change")
    }
    val container = SettingsContainer(
        scope = this,
        saver = saver,
        repository = repository,
        addressParser = parser,
        flags = BuildFlags(isDebug = false),
        preferences = preferences,
    )
    val store = container.store
    val ready = CompletableDeferred<Provider<SettingsState, SettingsIntent, Nothing>>()
    val subscription = with(store) {
        subscribe {
            states.first { it.appearance is AppearanceState.Content }
            ready.complete(this)
            awaitCancellation()
        }
    }
    try {
        use(ready.await())
    } finally {
        subscription.cancel()
        store.close()
    }
}
