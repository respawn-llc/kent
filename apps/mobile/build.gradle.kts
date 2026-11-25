import dev.detekt.gradle.Detekt

plugins {
    alias(libs.plugins.android.application) apply false
    alias(libs.plugins.android.kmp.library) apply false
    alias(libs.plugins.kotlin.multiplatform) apply false
    alias(libs.plugins.compose.compiler) apply false
    alias(libs.plugins.detekt)
}

dependencies {
    detektPlugins(libs.detekt.compose)
    detektPlugins(libs.detekt.ktlint)
}

detekt {
    buildUponDefaultConfig = true
    config.from("config/detekt.yml")
    autoCorrect = providers.gradleProperty("kent.detektAutoCorrect").map(String::toBooleanStrict).getOrElse(false)
}

tasks.named<Detekt>("detekt") {
    setSource(
        files(
            "androidApp/src",
            "shared/src",
            "build-logic/src",
            "androidApp/build.gradle.kts",
            "shared/build.gradle.kts",
            "build-logic/build.gradle.kts",
            "build-logic/settings.gradle.kts",
            "build.gradle.kts",
            "settings.gradle.kts",
        )
    )
    include("**/*.kt", "**/*.kts")
}
