import com.android.build.api.dsl.ApplicationExtension
import com.android.build.api.dsl.KotlinMultiplatformAndroidLibraryTarget
import org.jetbrains.kotlin.gradle.dsl.JvmTarget
import org.jetbrains.kotlin.gradle.dsl.KotlinMultiplatformExtension
import org.jetbrains.kotlin.gradle.plugin.mpp.Framework
import org.jetbrains.kotlin.gradle.plugin.mpp.KotlinNativeTarget
import org.jetbrains.kotlin.gradle.tasks.KotlinCompilationTask
import org.jetbrains.kotlin.gradle.tasks.KotlinJvmCompile
import java.util.Properties

val settings = Properties().apply {
    providers.fileContents(rootProject.layout.projectDirectory.file("build.properties")).asText.get().reader().use(::load)
}
val appID = settings.getProperty("APP_ID")
val minimumSdk = settings.getProperty("ANDROID_MIN_SDK").toInt()
val compileApi = settings.getProperty("ANDROID_COMPILE_SDK").toInt()
val compileMinor = settings.getProperty("ANDROID_COMPILE_SDK_MINOR").toInt()
val javaTarget = settings.getProperty("ANDROID_JVM_TARGET")
val moduleNamespace = providers.gradleProperty("namespace$path")
    .orElse("$appID.${path.removePrefix(":").replace(':', '.').replace('-', '.').lowercase()}")

tasks.withType<KotlinCompilationTask<*>>().configureEach {
    compilerOptions.freeCompilerArgs.addAll(settings.getProperty("KOTLIN_COMPILER_FLAGS").split(' '))
    compilerOptions.optIn.addAll(settings.getProperty("KOTLIN_OPT_INS").split(' '))
    compilerOptions.progressiveMode.set(true)
}
tasks.withType<KotlinJvmCompile>().configureEach {
    compilerOptions.freeCompilerArgs.addAll(settings.getProperty("KOTLIN_JVM_COMPILER_FLAGS").split(' '))
}

plugins.withId("com.android.application") {
    val releaseVersion = providers.fileContents(rootProject.layout.projectDirectory.file("../../VERSION")).asText.map(String::trim)
    val moduleRules = layout.projectDirectory.file("proguard-rules.pro").asFile
    extensions.configure<ApplicationExtension> {
        namespace = moduleNamespace.get()
        compileSdk {
            version = release(compileApi) { minorApiLevel = compileMinor }
        }
        defaultConfig {
            applicationId = appID
            minSdk = minimumSdk
            targetSdk = settings.getProperty("ANDROID_TARGET_SDK").toInt()
            versionName = releaseVersion.get()
        }
        compileOptions {
            sourceCompatibility = JavaVersion.toVersion(javaTarget)
            targetCompatibility = JavaVersion.toVersion(javaTarget)
        }
        buildTypes.named("release") {
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"))
            if (moduleRules.isFile) proguardFiles(moduleRules)
        }
    }
}

plugins.withId("com.android.kotlin.multiplatform.library") {
    val moduleRules = layout.projectDirectory.file("consumer-rules.pro").asFile
    extensions.configure<KotlinMultiplatformExtension> {
        targets.withType<KotlinMultiplatformAndroidLibraryTarget>().configureEach {
            namespace = moduleNamespace.get()
            compileSdk {
                version = release(compileApi) { minorApiLevel = compileMinor }
            }
            minSdk = minimumSdk
            compilerOptions.jvmTarget.set(JvmTarget.fromTarget(javaTarget))
            if (moduleRules.isFile) {
                optimization.consumerKeepRules.apply {
                    publish = true
                    file(moduleRules)
                }
            }
        }
        targets.withType<KotlinNativeTarget>().configureEach {
            val minimum = settings.getProperty("IOS_MINIMUM")
            binaries.withType<Framework>().configureEach {
                freeCompilerArgs += "-Xoverride-konan-properties=minVersion.ios=$minimum"
            }
        }
    }
}
