import java.util.Properties

plugins {
    alias(libs.plugins.android.application)
    alias(libs.plugins.compose.compiler)
    id("mobile.android")
}

val signRelease = providers.gradleProperty("kent.signRelease").map(String::toBooleanStrict).orElse(false)

android {
    defaultConfig {
        versionCode = 1
    }

    buildTypes.named("release") {
        if (signRelease.get()) {
            val signingFile = rootProject.file("local.properties")
            require(signingFile.isFile) { "Signed release requires apps/mobile/local.properties." }
            val signing = Properties().apply { signingFile.inputStream().use(::load) }
            fun requiredProperty(name: String): String = requireNotNull(signing.getProperty(name)?.takeIf(String::isNotBlank)) {
                "Signed release requires $name in apps/mobile/local.properties."
            }

            val keystore = rootProject.file("keystore.jks")
            require(keystore.isFile) { "Signed release requires apps/mobile/keystore.jks." }
            val password = requiredProperty("keystore.password")
            signingConfig = signingConfigs.create("localRelease") {
                storeFile = keystore
                storePassword = password
                keyAlias = requiredProperty("keystore.key")
                keyPassword = password
            }
        }
    }
}

dependencies {
    implementation(project(":shared"))
    implementation(libs.activity.compose)
}
