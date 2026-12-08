package sh.kent.mobile

import sh.kent.mobile.domain.ConnectionProbe
import sh.kent.mobile.navigation.AdaptiveNavigator
import sh.kent.mobile.navigation.NavigationComponent
import sh.kent.mobile.navigation.ModalNavigator

class AppNavigation(context: NavigationComponent, graph: AppGraph, probe: ConnectionProbe = graph.client) {
    internal val modal = ModalNavigator(context, ModalDestination.serializer(), ModalDestination::create)
    internal val appearance = appearanceReader(context.scope, graph.configuration, graph.preferences)
    internal val navigator = AdaptiveNavigator(context, Destination.Kent, Destination.serializer(), Destination::paneEligible) { route, child ->
        route.create(child, graph, probe)
    }
}
