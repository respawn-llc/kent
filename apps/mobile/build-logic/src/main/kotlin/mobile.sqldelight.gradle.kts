import org.jetbrains.kotlin.gradle.dsl.KotlinMultiplatformExtension

plugins {
    id("mobile.kmp")
    id("app.cash.sqldelight")
}

val catalog = versionCatalogs.named("libs")
extensions.configure<KotlinMultiplatformExtension> {
    sourceSets.commonMain.dependencies { api(catalog.findLibrary("sqldelight-runtime").get()) }
}
