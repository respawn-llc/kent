import com.android.build.api.dsl.ApplicationExtension
import com.android.build.api.dsl.KotlinMultiplatformAndroidLibraryTarget
import org.jetbrains.kotlin.gradle.dsl.KotlinMultiplatformExtension

val minimumSdk = 29
val compileApi = 37
val compileMinor = 0

plugins.withId("com.android.application") {
    extensions.configure<ApplicationExtension> {
        compileSdk {
            version = release(compileApi) { minorApiLevel = compileMinor }
        }
        defaultConfig.minSdk = minimumSdk
    }
}

plugins.withId("com.android.kotlin.multiplatform.library") {
    extensions.configure<KotlinMultiplatformExtension> {
        targets.withType<KotlinMultiplatformAndroidLibraryTarget>().configureEach {
            compileSdk {
                version = release(compileApi) { minorApiLevel = compileMinor }
            }
            minSdk = minimumSdk
        }
    }
}
