plugins {
    id("mobile.compose")
    alias(libs.plugins.metro)
}

kotlin {
    targets.withType<org.jetbrains.kotlin.gradle.plugin.mpp.KotlinNativeTarget>().configureEach {
        binaries.framework {
            baseName = "KentShared"
        }
    }

    sourceSets.commonMain.dependencies {
        api(projects.domain)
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
