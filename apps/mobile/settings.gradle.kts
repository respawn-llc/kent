pluginManagement {
    includeBuild("build-logic")
    repositories {
        google()
        mavenCentral()
        gradlePluginPortal()
    }
}

dependencyResolutionManagement {
    repositoriesMode.set(RepositoriesMode.FAIL_ON_PROJECT_REPOS)
    repositories {
        google()
        mavenCentral()
    }
}

rootProject.name = "kent-mobile"
enableFeaturePreview("TYPESAFE_PROJECT_ACCESSORS")
include(":detekt-rules")
include(":androidApp", ":shared", ":domain")
include(":arch", ":ui", ":feature:settings")
include(":data:connection")
include(":infra:local", ":infra:navigation", ":infra:network", ":infra:database")
