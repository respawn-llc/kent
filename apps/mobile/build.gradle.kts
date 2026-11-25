import com.android.build.api.dsl.ApplicationExtension
import dev.detekt.gradle.Detekt
import dev.detekt.gradle.extensions.DetektExtension
import org.jetbrains.kotlin.gradle.dsl.KotlinMultiplatformExtension

plugins {
    alias(libs.plugins.android.application) apply false
    alias(libs.plugins.android.kmp.library) apply false
    alias(libs.plugins.kotlin.multiplatform) apply false
    alias(libs.plugins.compose.compiler) apply false
    alias(libs.plugins.detekt) apply false
}

val detektPolicy = layout.projectDirectory.file("config/detekt.yml")
val detektAutoCorrect = providers.gradleProperty("kent.detektAutoCorrect").map(String::toBooleanStrict).orElse(false)
val rules = listOf(libs.detekt.compose, libs.detekt.ktlint)
allprojects {
    pluginManager.apply("dev.detekt")
    rules.forEach { dependencies.add("detektPlugins", it) }
    extensions.configure<DetektExtension> {
        buildUponDefaultConfig = true
        config.from(detektPolicy)
        autoCorrect = detektAutoCorrect.get()
    }
    val outputDirectory = layout.buildDirectory
    tasks.withType<Detekt>().configureEach {
        exclude { it.file.toPath().startsWith(outputDirectory.get().asFile.toPath()) }
    }
}

// One variant covers Android's main sources. Include the Android host compilations without linting main twice.
val androidAnalyses = setOf("detektDebug", "detektDebugUnitTest", "detektDebugAndroidTest", "detektMainAndroid", "detektHostTestAndroid")
val compilationAnalyses = subprojects.map { it.tasks.withType<Detekt>().matching { task -> task.name in androidAnalyses } }

val sourceOnlyInputs = provider {
    val kotlinDirectories = subprojects.flatMap { module ->
        val multiplatform = module.extensions.findByType<KotlinMultiplatformExtension>()
        val directories = multiplatform?.sourceSets?.flatMap { it.kotlin.srcDirs }
            ?: module.extensions.getByType<ApplicationExtension>().sourceSets.flatMap { sourceSet ->
                sourceSet.kotlin.directories.map(module::file)
            }
        val outputDirectory = module.layout.buildDirectory.get().asFile.toPath()
        directories.filterNot { it.toPath().startsWith(outputDirectory) }
    }
    val scripts = allprojects.map { it.buildFile } + file("settings.gradle.kts")
    val buildLogic = gradle.includedBuilds.map { included ->
        fileTree(included.projectDir) {
            include("*.gradle.kts", "src/**/*.kt", "src/**/*.kts")
        }
    }
    val compilationSources = compilationAnalyses.flatten().flatMap { it.source.files }
    files(kotlinDirectories, scripts, buildLogic).asFileTree.matching {
        include("**/*.kt", "**/*.kts")
    } - files(compilationSources)
}

tasks.named<Detekt>("detekt") {
    dependsOn(compilationAnalyses)
    setSource(sourceOnlyInputs)
    include("**/*.kt", "**/*.kts")
}
