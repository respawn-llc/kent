package sh.kent.mobile.navigation

import com.arkivanov.decompose.ComponentContext
import com.arkivanov.decompose.router.slot.SlotNavigation
import com.arkivanov.decompose.router.slot.activate
import com.arkivanov.decompose.router.slot.childSlot
import com.arkivanov.decompose.router.slot.dismiss
import com.arkivanov.decompose.router.stack.StackNavigation
import com.arkivanov.decompose.router.stack.childStack
import com.arkivanov.decompose.router.stack.pop
import com.arkivanov.decompose.router.stack.pushToFront
import com.arkivanov.essenty.backhandler.BackCallback
import kotlinx.serialization.KSerializer

class PaneStack<R : Any, T : Any>(context: ComponentContext, initial: R, serializer: KSerializer<R>, factory: (R, ComponentContext) -> T) {
    val navigation = StackNavigation<R>()
    val children = context.childStack(navigation, serializer, initial, childFactory = factory)
}

class AdaptiveNavigator<R : Any, T : Any>(
    context: ComponentContext,
    private val initial: R,
    serializer: KSerializer<R>,
    private val eligible: (R) -> Boolean,
    factory: (R, ComponentContext) -> T,
) {
    val primary = PaneStack(context, initial, serializer, factory)
    private val slot = SlotNavigation<R>()
    val secondary = context.childSlot(slot, serializer, childFactory = { route, child -> PaneStack(child, route, serializer, factory) })
    private val back = BackCallback(isEnabled = false) { goBack() }
    private var wide = false
    private var inputBlocked = false

    init {
        context.backHandler.register(back)
    }

    fun present(twoPanesFit: Boolean, animating: Boolean = inputBlocked) {
        wide = twoPanesFit
        inputBlocked = animating
        back.isEnabled = animating || secondary.value.child != null || primary.children.value.backStack.isNotEmpty()
    }

    internal fun presentation(twoPanesFit: Boolean): PanePresentation<T> {
        val first = primary.children.value
        val active = secondary.value.child?.instance
        val detail = active?.children?.value?.active
        val split = detail != null && twoPanesFit && primaryPermitsPane() && eligible(detail.configuration)
        return PanePresentation(
            main = if (split) first.active.instance else detail?.instance ?: first.active.instance,
            side = detail?.instance?.takeIf { split },
            mainBack = !split && (detail != null || first.backStack.isNotEmpty()),
        )
    }

    fun open(route: R) {
        if (inputBlocked) return
        val active = secondary.value.child?.instance
        val visible = presentation(wide)
        if (primary.children.value.active.configuration == route && visible.main === primary.children.value.active.instance) return
        when {
            active != null -> active.navigation.pushToFront(route)
            wide && eligible(route) && primaryPermitsPane() -> slot.activate(route)
            else -> primary.navigation.pushToFront(route)
        }
        present(wide)
    }

    fun goBack() {
        if (inputBlocked) return
        val active = secondary.value.child?.instance
        when {
            active == null -> primary.navigation.pop()
            wide && active.children.value.backStack.isNotEmpty() -> active.navigation.pop()
            else -> slot.dismiss()
        }
        present(wide)
    }

    private fun primaryPermitsPane(): Boolean {
        val route = primary.children.value.active.configuration
        return route == initial || eligible(route)
    }
}

internal data class PanePresentation<T : Any>(val main: T, val side: T?, val mainBack: Boolean)
