import org.jetbrains.kotlin.gradle.dsl.KotlinMultiplatformExtension

plugins {
    id("mobile.kmp")
    id("app.cash.sqldelight")
}

val catalog = versionCatalogs.named("libs")
extensions.configure<KotlinMultiplatformExtension> {
    sourceSets.commonMain.dependencies { api(catalog.findLibrary("sqldelight-runtime").get()) }
    sourceSets.androidMain.dependencies { implementation(catalog.findLibrary("sqldelight-android").get()) }
    sourceSets.iosMain.dependencies { implementation(catalog.findLibrary("sqldelight-native").get()) }
}
