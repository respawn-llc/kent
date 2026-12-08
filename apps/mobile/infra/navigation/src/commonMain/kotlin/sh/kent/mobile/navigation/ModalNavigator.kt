package sh.kent.mobile.navigation

import androidx.compose.material3.BasicAlertDialog
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.Surface
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.ui.unit.Dp
import com.arkivanov.decompose.extensions.compose.subscribeAsState
import com.arkivanov.decompose.router.slot.SlotNavigation
import com.arkivanov.decompose.router.slot.activate
import com.arkivanov.decompose.router.slot.childSlot
import com.arkivanov.decompose.router.slot.dismiss
import kotlinx.serialization.KSerializer

sealed interface ModalContent {
    @Composable fun Content()

    interface Dialog : ModalContent
    interface Sheet : ModalContent
}

class ModalNavigator<R : Any>(
    parent: NavigationComponent,
    serializer: KSerializer<R>,
    create: (R, NavigationComponent) -> ModalContent,
) {
    private val navigation = SlotNavigation<R>()
    private val slot = parent.childSlot(navigation, serializer, key = "modal") { route, child ->
        create(route, NavigationComponent(child))
    }

    fun show(route: R) = navigation.activate(route)
    fun dismiss() = navigation.dismiss()

    @OptIn(ExperimentalMaterial3Api::class)
    @Composable
    fun Host(paneWidth: Dp) {
        val state by slot.subscribeAsState()
        when (val child = state.child?.instance) {
            is ModalContent.Dialog -> BasicAlertDialog(onDismissRequest = ::dismiss) {
                Surface { child.Content() }
            }
            is ModalContent.Sheet -> ModalBottomSheet(onDismissRequest = ::dismiss, sheetMaxWidth = paneWidth) {
                child.Content()
            }
            null -> Unit
        }
    }
}
