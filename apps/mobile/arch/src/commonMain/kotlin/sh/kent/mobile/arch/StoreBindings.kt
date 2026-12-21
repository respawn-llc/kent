package sh.kent.mobile.arch

import dev.zacsweers.metro.AppScope
import dev.zacsweers.metro.BindingContainer
import dev.zacsweers.metro.Provides
import dev.zacsweers.metro.SingleIn

@BindingContainer
object StoreBindings {
    @Provides
    @SingleIn(AppScope::class)
    fun configuration(buildFlags: BuildFlags): StoreConfiguration = StoreConfiguration(buildFlags)
}
