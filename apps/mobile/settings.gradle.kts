import java.util.Properties

pluginManagement {
    includeBuild("build-logic")
    repositories {
        google()
        mavenCentral()
        gradlePluginPortal()
    }
}

val buildSettings = Properties().apply {
    providers.fileContents(layout.settingsDirectory.file("build.properties")).asText.get().reader().use(::load)
}
val requiredJava = buildSettings.getProperty("GRADLE_JAVA_VERSION").toInt()
val daemonJava = Runtime.version().feature()
check(daemonJava == requiredJava) {
    "Mobile Gradle requires a Java $requiredJava daemon, but is running on Java $daemonJava. " +
        "Select Java $requiredJava in your mobile Gradle JVM or daemon criteria."
}

dependencyResolutionManagement {
    repositoriesMode.set(RepositoriesMode.FAIL_ON_PROJECT_REPOS)
    repositories {
        google()
        mavenCentral()
    }
}

rootProject.name = "kent-mobile"
include(":androidApp", ":shared")
