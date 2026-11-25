import java.util.Properties

plugins {
    alias(libs.plugins.android.application)
    alias(libs.plugins.compose.compiler)
    id("kent.android-platform")
}

val appConfig = Properties().apply {
    rootProject.file("App.xcconfig").reader().use(::load)
}

val signRelease = providers.gradleProperty("kent.signRelease").map(String::toBooleanStrict).orElse(false)

android {
    namespace = "sh.kent.mobile.android"

    defaultConfig {
        applicationId = requireNotNull(appConfig.getProperty("PRODUCT_BUNDLE_IDENTIFIER"))
        targetSdk = 37
        versionCode = 1
        versionName = "1.0"
    }

    buildTypes.named("release") {
        isMinifyEnabled = true
        proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"))

        if (signRelease.get()) {
            val signingFile = rootProject.file("keystore.properties")
            require(signingFile.isFile) { "Signed release requires apps/mobile/keystore.properties." }
            val signing = Properties().apply { signingFile.inputStream().use(::load) }
            fun requiredProperty(name: String): String = requireNotNull(signing.getProperty(name)?.takeIf(String::isNotBlank)) {
                "Signed release requires $name in apps/mobile/keystore.properties."
            }

            signingConfig = signingConfigs.create("localRelease") {
                storeFile = signingFile.canonicalFile.parentFile.resolve(requiredProperty("storeFile"))
                require(storeFile?.isFile == true) { "The keystore specified in apps/mobile/keystore.properties does not exist." }
                storePassword = requiredProperty("storePassword")
                keyAlias = requiredProperty("keyAlias")
                keyPassword = requiredProperty("keyPassword")
            }
        }
    }
}

dependencies {
    implementation(project(":shared"))
    implementation(libs.activity.compose)
}
