package sh.kent.mobile.navigation

import com.arkivanov.decompose.ComponentContext
import com.arkivanov.decompose.router.slot.SlotNavigation
import com.arkivanov.decompose.router.slot.activate
import com.arkivanov.decompose.router.slot.childSlot
import com.arkivanov.decompose.router.slot.dismiss
import com.arkivanov.decompose.router.stack.StackNavigation
import com.arkivanov.decompose.router.stack.childStack
import com.arkivanov.decompose.router.stack.navigate
import kotlinx.serialization.KSerializer

internal class PaneStack<R : Any, T : Any>(context: ComponentContext, initial: R, serializer: KSerializer<R>, factory: (R, ComponentContext) -> T) {
    val backHandler = context.backHandler
    val navigation = StackNavigation<R>()
    val children = context.childStack(navigation, serializer, initial, childFactory = factory)
}

class AdaptiveNavigator<R : Any, T : Any>(
    context: NavigationComponent,
    private val initial: R,
    serializer: KSerializer<R>,
    private val eligible: (R) -> Boolean,
    factory: (R, NavigationComponent) -> T,
) {
    private val childFactory = { route: R, child: ComponentContext -> factory(route, NavigationComponent(child)) }
    internal val primary = PaneStack(context, initial, serializer, childFactory)
    private val slot = SlotNavigation<R>()
    internal val backHandler = context.backHandler
    internal val secondary = context.childSlot(slot, serializer, key = "secondary") { route, child ->
        PaneStack(child, route, serializer, childFactory)
    }

    internal fun showsSideBySide(twoPanesFit: Boolean, primaryRoute: R, secondaryRoute: R?): Boolean =
        twoPanesFit && (primaryRoute == initial || eligible(primaryRoute)) && secondaryRoute != null && eligible(secondaryRoute)

    fun open(route: R, wide: Boolean) {
        val active = secondary.value.child?.instance
        val primaryRoute = primary.children.value.active.configuration
        val split = showsSideBySide(wide, primaryRoute, active?.children?.value?.active?.configuration)
        if (primaryRoute == route && (active == null || split)) return
        when {
            active != null -> active.select(route)
            showsSideBySide(wide, primaryRoute, route) -> slot.activate(route)
            else -> primary.select(route)
        }
    }

    internal fun dismissSecondary(owner: PaneStack<R, T>) {
        if (secondary.value.child?.instance === owner) slot.dismiss()
    }

    private fun PaneStack<R, T>.select(route: R) = navigation.navigate { stack ->
        if (stack.last() == route) stack else stack.filterNot { it == route } + route
    }
}
