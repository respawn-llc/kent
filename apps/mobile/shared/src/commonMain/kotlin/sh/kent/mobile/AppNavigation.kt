package sh.kent.mobile

import com.arkivanov.decompose.ComponentContext
import sh.kent.mobile.domain.ConnectionProbe
import sh.kent.mobile.navigation.AdaptiveNavigator

class AppNavigation(context: ComponentContext, graph: AppGraph, probe: ConnectionProbe = graph.client) {
    internal val navigator = AdaptiveNavigator(context, Destination.Kent, Destination.serializer(), Destination::paneEligible) { route, child ->
        route.create(child, graph, probe)
    }
}
