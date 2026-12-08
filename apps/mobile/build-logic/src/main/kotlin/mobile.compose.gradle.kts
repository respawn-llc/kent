plugins {
    id("mobile.kmp")
}

pluginManager.apply("org.jetbrains.compose")
pluginManager.apply("org.jetbrains.kotlin.plugin.compose")

val catalog = extensions.getByType<VersionCatalogsExtension>().named("libs")
dependencies.add("commonMainImplementation", catalog.findLibrary("compose-runtime").get())
