import org.gradle.api.tasks.testing.Test

plugins {
    id("mobile.android")
    id("org.jetbrains.kotlin.multiplatform")
    id("com.android.kotlin.multiplatform.library")
    id("com.android.lint")
}

// Gradle generates catalog accessors for project scripts, not for precompiled convention scripts.
val catalog = versionCatalogs.named("libs")
kotlin {
    android {
        withHostTest {}
    }
    iosArm64()
    iosSimulatorArm64()
    sourceSets.named("androidHostTest") {
        dependencies {
            implementation(catalog.findLibrary("kotest-runner").get())
            runtimeOnly(catalog.findLibrary("junit-platform-launcher").get())
        }
    }
}

tasks.withType<Test>().configureEach { useJUnitPlatform() }
