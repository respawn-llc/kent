import com.android.build.api.dsl.ApplicationExtension
import dev.detekt.gradle.Detekt
import dev.detekt.gradle.extensions.DetektExtension
import nl.littlerobots.vcu.plugin.versionSelector
import org.jetbrains.kotlin.gradle.dsl.KotlinMultiplatformExtension
import org.jetbrains.kotlin.gradle.plugin.KotlinPlatformType

plugins {
    alias(libs.plugins.android.application) apply false
    alias(libs.plugins.android.kmp.library) apply false
    alias(libs.plugins.kotlin.multiplatform) apply false
    alias(libs.plugins.compose.compiler) apply false
    alias(libs.plugins.compose) apply false
    alias(libs.plugins.metro) apply false
    alias(libs.plugins.detekt) apply false
    alias(libs.plugins.version.catalog.update)
}

versionCatalogUpdate {
    versionSelector {
        it.candidate.version.split('.', '-', '_').none { part ->
            part.trimEnd { it.isDigit() }.equals("alpha", ignoreCase = true)
        }
    }
    keep {
        keepUnusedVersions.set(true)
    }
}

val detektPolicy = layout.projectDirectory.file("config/detekt.yml")
val detektAutoCorrect = providers.gradleProperty("kent.detektAutoCorrect").map(String::toBooleanStrict).orElse(false)
val rules = listOf(libs.detekt.compose, libs.detekt.ktlint)
val mobileRules = projects.detektRules
val releaseAnalysis = "detektRelease"
allprojects {
    pluginManager.apply("dev.detekt")
    rules.forEach { dependencies.add("detektPlugins", it) }
    if (path != mobileRules.path) {
        dependencies.add("detektPlugins", mobileRules)
    }
    extensions.configure<DetektExtension> {
        buildUponDefaultConfig = true
        config.from(detektPolicy)
        autoCorrect = detektAutoCorrect.get()
    }
    val outputDirectory = layout.buildDirectory
    tasks.withType<Detekt>().configureEach {
        basePath.set(rootDir.path)
        exclude { it.file.toPath().startsWith(outputDirectory.get().asFile.toPath()) }
    }
    pluginManager.withPlugin("com.android.application") {
        val android = extensions.getByType<ApplicationExtension>()
        val releaseRoots = android.sourceSets.named("release").map { release ->
            release.kotlin.directories.map { file(it).toPath() }
        }
        tasks.withType<Detekt>().matching { it.name == releaseAnalysis }.configureEach {
            // Debug already analyzes the Kotlin sources shared by both variants.
            exclude { entry -> !entry.isDirectory && releaseRoots.get().none { entry.file.toPath().startsWith(it) } }
        }
    }
}

val compilationAnalyses = provider {
    subprojects.flatMap { module ->
        val tasks = when {
            module.pluginManager.hasPlugin("com.android.application") ->
                listOf("detektMain", "detektDebugUnitTest", "detektDebugAndroidTest")
            module.pluginManager.hasPlugin("com.android.kotlin.multiplatform.library") ->
                listOf("detektMainAndroid", "detektHostTestAndroid")
            else -> emptyList()
        }
        tasks.map { "${module.path}:$it" }
    }
}

val sourceOnlyInputs = provider {
    // Detekt's compilation tasks use JVM type resolution; native-only files run the source rules.
    val kotlinDirectories = subprojects.flatMap { module ->
        val multiplatform = module.extensions.findByType<KotlinMultiplatformExtension>() ?: return@flatMap emptyList()
        val sourcesByPlatform = multiplatform.targets.groupBy { it.platformType }.mapValues { (_, targets) ->
            targets.flatMap { target -> target.compilations.flatMap { it.allKotlinSourceSets } }.toSet()
        }
        val nativeOnly = sourcesByPlatform[KotlinPlatformType.native].orEmpty() - sourcesByPlatform[KotlinPlatformType.androidJvm].orEmpty()
        val outputDirectory = module.layout.buildDirectory.get().asFile.toPath()
        nativeOnly.flatMap { it.kotlin.srcDirs }.filterNot { it.toPath().startsWith(outputDirectory) }
    }
    val scripts = allprojects.map { it.buildFile } + file("settings.gradle.kts")
    val buildLogic = gradle.includedBuilds.map { included ->
        fileTree(included.projectDir) {
            include("*.gradle.kts", "src/**/*.kt", "src/**/*.kts")
        }
    }
    files(kotlinDirectories, scripts, buildLogic)
}

tasks.named<Detekt>("detekt") {
    dependsOn(compilationAnalyses)
    setSource(sourceOnlyInputs)
    include("**/*.kt", "**/*.kts")
}
