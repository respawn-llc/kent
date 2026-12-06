import com.android.build.api.variant.SigningConfigInfo
import java.io.IOException
import java.nio.file.Files
import java.nio.file.NoSuchFileException
import java.nio.file.attribute.BasicFileAttributes
import java.security.KeyStore
import java.util.Properties

plugins {
    alias(libs.plugins.android.application)
    alias(libs.plugins.compose.compiler)
    id("mobile.android")
}

fun discoverReleaseSigning(): SigningConfigInfo? {
    val signingFile = rootProject.layout.projectDirectory.file("local.properties").asFile
    val keystore = rootProject.layout.projectDirectory.file("keystore.jks").asFile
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
    return if (keystorePresent && alias != null && password != null) {
        SigningConfigInfo(keystore, password, alias, password, KeyStore.getDefaultType())
    } else {
        null
    }
}

androidComponents.onVariants(androidComponents.selector().withBuildType("release")) { variant ->
    // Registering even an empty provider enables AGP signing validation.
    val signing = try {
        discoverReleaseSigning()?.let { config -> providers.provider { config } }
    } catch (error: GradleException) {
        providers.provider<SigningConfigInfo> { throw error }
    }
    if (signing != null) {
        variant.signingConfig.from(signing)
    }
}

dependencies {
    implementation(projects.shared)
    implementation(libs.activity.compose)
    implementation(libs.compose.foundation)
    implementation(libs.window)
    implementation(libs.splashscreen)
}
