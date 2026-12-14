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
include(":infra:local", ":data:settings")
include(":arch", ":infra:navigation", ":feature:settings")
include(":ui")
include(":infra:network")
include(":infra:database")
