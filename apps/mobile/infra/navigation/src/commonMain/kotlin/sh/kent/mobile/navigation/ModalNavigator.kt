package sh.kent.mobile.navigation

import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.ui.unit.Dp
import com.arkivanov.decompose.extensions.compose.subscribeAsState
import com.arkivanov.decompose.router.slot.SlotNavigation
import com.arkivanov.decompose.router.slot.activate
import com.arkivanov.decompose.router.slot.childSlot
import com.arkivanov.decompose.router.slot.dismiss
import kotlinx.serialization.KSerializer

sealed interface ModalContent {
    interface Dialog : ModalContent {
        @Composable fun Content(onDismissRequest: () -> Unit)
    }

    interface Sheet : ModalContent {
        @Composable fun Content()
    }
}

class ModalNavigator<R : Any>(parent: NavigationComponent, serializer: KSerializer<R>, create: (R, NavigationComponent) -> ModalContent) {
    private data class Entry(val component: NavigationComponent, val content: ModalContent)

    private val navigation = SlotNavigation<R>()
    private val slot = parent.childSlot(navigation, serializer, key = "modal") { route, child ->
        val component = NavigationComponent(child)
        Entry(component, create(route, component))
    }

    fun show(route: R) = navigation.activate(route)
    fun dismiss() = navigation.dismiss()

    @OptIn(ExperimentalMaterial3Api::class)
    @Composable
    fun Host(paneWidth: Dp) {
        val state by slot.subscribeAsState()
        val entry = state.child?.instance ?: return
        key(entry) {
            entry.component.Content {
                when (val content = entry.content) {
                    is ModalContent.Dialog -> content.Content(onDismissRequest = ::dismiss)
                    is ModalContent.Sheet -> ModalBottomSheet(onDismissRequest = ::dismiss, sheetMaxWidth = paneWidth) {
                        content.Content()
                    }
                }
            }
        }
    }
}
