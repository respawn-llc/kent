package sh.kent.mobile

import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import kotlinx.serialization.Serializable
import org.jetbrains.compose.resources.stringResource
import sh.kent.mobile.navigation.ModalContent
import sh.kent.mobile.navigation.NavigationComponent
import sh.kent.mobile.resources.Res
import sh.kent.mobile.resources.kent
import sh.kent.mobile.settings.SettingsContainer
import sh.kent.mobile.settings.SettingsScreen

@Serializable
internal sealed class Destination(val paneEligible: Boolean) {
    @Serializable
    data object Kent : Destination(false)

    @Serializable
    data object Settings : Destination(true)

    fun create(entry: NavigationComponent, settings: SettingsContainer.Factory): @Composable (Boolean) -> Unit = when (this) {
        is Kent -> { _ ->
            Box(modifier = Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
                Text(text = stringResource(Res.string.kent))
            }
        }
        is Settings -> settings.create(entry.scope, entry.stateKeeper).let { container ->
            { supportsColors -> entry.Content { SettingsScreen(container, supportsColors) } }
        }
    }
}

@Serializable
internal sealed interface ModalDestination {
    fun create(entry: NavigationComponent): ModalContent
}
