import java.util.Properties

plugins {
    alias(libs.plugins.kotlin.multiplatform)
    alias(libs.plugins.android.kmp.library)
    id("com.android.lint")
    alias(libs.plugins.compose)
    alias(libs.plugins.compose.compiler)
    alias(libs.plugins.metro)
    id("kent.android-platform")
}

kotlin {
    val iosMinimum = providers.fileContents(rootProject.layout.projectDirectory.file("App.xcconfig")).asText.map {
        val config = Properties().apply { load(it.reader()) }
        requireNotNull(config.getProperty("IPHONEOS_DEPLOYMENT_TARGET"))
    }

    android {
        namespace = "sh.kent.mobile.shared"
        withHostTest {}
    }

    listOf(iosArm64(), iosSimulatorArm64()).forEach { target ->
        target.binaries.framework {
            baseName = "KentShared"
            freeCompilerArgs += "-Xoverride-konan-properties=minVersion.ios=${iosMinimum.get()}"
        }
    }

    sourceSets.commonMain.dependencies {
        api(libs.compose.runtime)
        implementation(libs.compose.foundation)
        implementation(libs.compose.material3)
    }

    sourceSets.named("androidHostTest") {
        dependencies {
            implementation(libs.kotest.runner)
            runtimeOnly(libs.junit.platform.launcher)
        }
    }
}

tasks.withType<Test>().configureEach {
    useJUnitPlatform()
}
