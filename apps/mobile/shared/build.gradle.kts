plugins {
    id("mobile.compose")
    alias(libs.plugins.metro)
    alias(libs.plugins.serialization)
}

kotlin {
    targets.withType<org.jetbrains.kotlin.gradle.plugin.mpp.KotlinNativeTarget>().configureEach {
        binaries.framework {
            baseName = "KentShared"
            export(projects.infra.navigation)
            linkerOpts("-lsqlite3")
        }
    }

    sourceSets.commonMain.dependencies {
        api(projects.domain)
        implementation(libs.serialization.json)
        api(projects.feature.settings)
        api(projects.infra.navigation)
        implementation(projects.ui)
        implementation(projects.infra.network)
        implementation(projects.infra.local)
        api(projects.infra.database)
        implementation(projects.data.settings)
        api(libs.compose.runtime)
        implementation(libs.compose.foundation)
        implementation(libs.compose.material3)
        implementation(libs.compose.resources)
    }
}

compose.resources {
    packageOfResClass = "sh.kent.mobile.resources"
    generateResClass = always
}
