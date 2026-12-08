import com.android.build.api.dsl.KotlinMultiplatformAndroidLibraryTarget
import org.gradle.api.tasks.testing.Test
import org.jetbrains.kotlin.gradle.dsl.KotlinMultiplatformExtension

plugins {
    id("mobile.android")
}

pluginManager.apply("org.jetbrains.kotlin.multiplatform")
pluginManager.apply("com.android.kotlin.multiplatform.library")
pluginManager.apply("com.android.lint")

// Gradle generates catalog accessors for project scripts, not for precompiled convention scripts.
val catalog = versionCatalogs.named("libs")
extensions.configure<KotlinMultiplatformExtension> {
    targets.withType<KotlinMultiplatformAndroidLibraryTarget>().configureEach {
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
