package sh.kent.mobile.navigation

import androidx.compose.animation.AnimatedVisibility
import androidx.compose.animation.core.MutableTransitionState
import androidx.compose.animation.fadeIn
import androidx.compose.foundation.gestures.detectTapGestures
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.foundation.layout.widthIn
import androidx.compose.material3.AlertDialogDefaults
import androidx.compose.material3.BottomSheet
import androidx.compose.material3.BottomSheetDefaults
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.SheetValue
import androidx.compose.material3.Surface
import androidx.compose.material3.rememberBottomSheetState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import com.arkivanov.decompose.extensions.compose.subscribeAsState
import com.arkivanov.decompose.router.slot.SlotNavigation
import com.arkivanov.decompose.router.slot.activate
import com.arkivanov.decompose.router.slot.childSlot
import com.arkivanov.decompose.router.slot.dismiss
import kotlinx.coroutines.launch
import kotlinx.serialization.KSerializer

sealed interface ModalContent {
    interface Dialog : ModalContent {
        /** Body of the dialog surface owned by [ModalNavigator.Host]. */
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
        val sheetState = if (entry.content is ModalContent.Sheet) {
            rememberBottomSheetState(SheetValue.Hidden)
        } else {
            null
        }
        val scope = rememberCoroutineScope()
        val removeEntry = { if (slot.value.child?.instance === entry) dismiss() }
        val requestDismiss: () -> Unit = {
            if (slot.value.child?.instance === entry) {
                if (sheetState == null) {
                    removeEntry()
                } else {
                    scope.launch {
                        sheetState.hide()
                        removeEntry()
                    }
                }
            }
        }
        val dismissOnTap by rememberUpdatedState(requestDismiss)
        // A single window owns the scrim and focus for the whole time the slot is occupied.
        Dialog(onDismissRequest = requestDismiss, properties = DialogProperties(usePlatformDefaultWidth = false)) {
            Box(Modifier.fillMaxSize()) {
                Box(Modifier.matchParentSize().pointerInput(Unit) { detectTapGestures { dismissOnTap() } })
                when (val content = entry.content) {
                    is ModalContent.Dialog -> Box(Modifier.align(Alignment.Center).safeDrawingPadding().widthIn(max = paneWidth)) {
                        Surface(
                            shape = AlertDialogDefaults.shape,
                            color = AlertDialogDefaults.containerColor,
                            tonalElevation = AlertDialogDefaults.TonalElevation,
                        ) {
                            EntryContent(entry) {
                                content.Content(onDismissRequest = removeEntry)
                            }
                        }
                    }
                    is ModalContent.Sheet -> {
                        checkNotNull(sheetState)
                        BottomSheet(
                            modifier = Modifier.align(Alignment.TopCenter),
                            state = sheetState,
                            onDismissRequest = removeEntry,
                            maxWidth = paneWidth,
                            contentWindowInsets = { BottomSheetDefaults.modalWindowInsets },
                        ) {
                            EntryContent(entry) { content.Content() }
                        }
                        if (sheetState.hasExpandedState) {
                            LaunchedEffect(sheetState, entry) {
                                if (sheetState.targetValue == SheetValue.Hidden) sheetState.show()
                            }
                        }
                    }
                }
            }
        }
    }

    @Composable
    private fun EntryContent(entry: Entry, content: @Composable () -> Unit): Unit = key(entry) {
        val visible = remember { MutableTransitionState(false).apply { targetState = true } }
        AnimatedVisibility(visible, enter = fadeIn(MaterialTheme.motionScheme.defaultEffectsSpec())) {
            entry.component.Content(content)
        }
    }
}
