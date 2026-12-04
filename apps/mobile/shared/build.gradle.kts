plugins {
    alias(libs.plugins.kotlin.multiplatform)
    alias(libs.plugins.android.kmp.library)
    id("com.android.lint")
    alias(libs.plugins.compose)
    alias(libs.plugins.compose.compiler)
    alias(libs.plugins.metro)
    id("mobile.android")
}

kotlin {
    android {
        withHostTest {}
    }

    listOf(iosArm64(), iosSimulatorArm64()).forEach { target ->
        target.binaries.framework {
            baseName = "KentShared"
        }
    }

    sourceSets.commonMain.dependencies {
        api(libs.compose.runtime)
        implementation(libs.compose.foundation)
        implementation(libs.compose.material3)
        implementation(libs.compose.resources)
    }

    sourceSets.named("androidHostTest") {
        dependencies {
            implementation(libs.kotest.runner)
            runtimeOnly(libs.junit.platform.launcher)
        }
    }
}

compose.resources {
    packageOfResClass = "sh.kent.mobile.resources"
    generateResClass = always
}

tasks.withType<Test>().configureEach {
    useJUnitPlatform()
}
