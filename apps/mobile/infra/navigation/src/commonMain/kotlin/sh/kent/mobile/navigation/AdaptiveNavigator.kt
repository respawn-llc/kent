package sh.kent.mobile.navigation

import com.arkivanov.decompose.ComponentContext
import com.arkivanov.decompose.router.slot.SlotNavigation
import com.arkivanov.decompose.router.slot.activate
import com.arkivanov.decompose.router.slot.childSlot
import com.arkivanov.decompose.router.slot.dismiss
import com.arkivanov.decompose.router.stack.StackNavigation
import com.arkivanov.decompose.router.stack.childStack
import com.arkivanov.decompose.router.stack.pop
import com.arkivanov.decompose.router.stack.pushNew
import com.arkivanov.essenty.backhandler.BackCallback
import kotlinx.serialization.KSerializer

class PaneStack<R : Any, T : Any>(context: ComponentContext, initial: R, serializer: KSerializer<R>, factory: (R, ComponentContext) -> T) {
    val navigation = StackNavigation<R>()
    val children = context.childStack(navigation, serializer, initial, childFactory = factory)
}

class AdaptiveNavigator<R : Any, T : Any>(
    context: ComponentContext,
    initial: R,
    serializer: KSerializer<R>,
    private val eligible: (R) -> Boolean,
    factory: (R, ComponentContext) -> T,
) {
    val primary = PaneStack(context, initial, serializer, factory)
    private val slot = SlotNavigation<R>()
    val secondary = context.childSlot(slot, serializer, childFactory = { route, child -> PaneStack(child, route, serializer, factory) })
    private val back = BackCallback(isEnabled = false) { goBack() }
    private var wide = false

    init {
        context.backHandler.register(back)
    }

    fun present(twoPanesFit: Boolean) {
        wide = twoPanesFit
        back.isEnabled = secondary.value.child != null || primary.children.value.backStack.isNotEmpty()
    }

    fun showsTwoPanes(twoPanesFit: Boolean, secondaryRoute: R?): Boolean = twoPanesFit && secondaryRoute != null && eligible(secondaryRoute)

    fun open(route: R) {
        val active = secondary.value.child?.instance
        when {
            active != null -> active.navigation.pushNew(route)
            wide && eligible(route) -> slot.activate(route)
            else -> primary.navigation.pushNew(route)
        }
        present(wide)
    }

    fun goBack() {
        val active = secondary.value.child?.instance
        when {
            active == null -> primary.navigation.pop()
            active.children.value.backStack.isNotEmpty() && (wide || !eligible(active.children.value.active.configuration)) -> active.navigation.pop()
            else -> slot.dismiss()
        }
        present(wide)
    }
}
