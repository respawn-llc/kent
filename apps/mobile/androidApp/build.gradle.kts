import java.io.IOException
import java.nio.file.Files
import java.nio.file.NoSuchFileException
import java.nio.file.attribute.BasicFileAttributes
import java.util.Properties

plugins {
    alias(libs.plugins.android.application)
    alias(libs.plugins.compose.compiler)
    id("mobile.android")
}

android {
    defaultConfig {
        versionCode = 1
    }
}

val signingFile = rootProject.layout.projectDirectory.file("local.properties").asFile
val keystore = rootProject.layout.projectDirectory.file("keystore.jks").asFile
// Just selects this task for release builds. Keep release discovery out of debug and IDE sync.
if (":androidApp:assembleRelease" in gradle.startParameter.taskNames) {
    val settings = Properties()
    try {
        Files.newInputStream(signingFile.toPath()).use(settings::load)
    } catch (_: NoSuchFileException) {
        // Missing local settings are normal for an unsigned build.
    } catch (error: IOException) {
        throw GradleException("Cannot read Android signing settings from local.properties.", error)
    } catch (_: IllegalArgumentException) {
        throw GradleException("Cannot parse Android signing settings in local.properties.")
    }
    val keystorePresent = try {
        Files.readAttributes(keystore.toPath(), BasicFileAttributes::class.java)
        true
    } catch (_: NoSuchFileException) {
        false
    } catch (error: IOException) {
        throw GradleException("Cannot inspect Android signing input keystore.jks.", error)
    }
    val alias = settings.getProperty("keystore.key")
    val password = settings.getProperty("keystore.password")
    if (keystorePresent && alias != null && password != null) {
        android {
            val localRelease = signingConfigs.create("localRelease") {
                storeFile = keystore
                storePassword = password
                keyAlias = alias
                keyPassword = password
            }
            buildTypes.named("release") {
                signingConfig = localRelease
            }
        }
    }
}

dependencies {
    implementation(project(":shared"))
    implementation(libs.activity.compose)
    implementation(libs.splashscreen)
}
