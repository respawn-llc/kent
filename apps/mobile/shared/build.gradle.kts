import com.android.build.api.dsl.KotlinMultiplatformAndroidLibraryTarget

plugins {
    id("mobile.compose")
    alias(libs.plugins.metro)
    alias(libs.plugins.serialization)
}

kotlin {
    targets.withType<KotlinMultiplatformAndroidLibraryTarget>().configureEach {
        androidResources.enable = true
    }
    targets.withType<org.jetbrains.kotlin.gradle.plugin.mpp.KotlinNativeTarget>().configureEach {
        binaries.framework {
            baseName = "KentShared"
            export(projects.infra.navigation)
            linkerOpts("-lsqlite3")
        }
    }

    sourceSets.commonMain.dependencies {
        implementation(projects.arch)
        implementation(projects.domain)
        implementation(libs.serialization.json)
        implementation(libs.coroutines)
        implementation(libs.kermit)
        implementation(projects.feature.settings)
        api(projects.infra.navigation)
        implementation(projects.ui)
        implementation(projects.infra.network)
        implementation(projects.infra.local)
        implementation(projects.infra.database)
        implementation(projects.data.settings)
        api(libs.compose.runtime)
        implementation(libs.compose.foundation)
        implementation(libs.compose.material3)
        implementation(libs.compose.resources)
    }
    sourceSets.androidMain.dependencies { api(projects.arch) }
}

compose.resources {
    packageOfResClass = "sh.kent.mobile.resources"
    generateResClass = always
}
