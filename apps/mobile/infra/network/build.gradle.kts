import sh.kent.mobile.buildlogic.GenerateProtocolVersion

plugins {
    id("mobile.kmp")
    alias(libs.plugins.metro)
}

val generateProtocolVersion = tasks.register<GenerateProtocolVersion>("generateProtocolVersion") {
    definition.set(rootProject.layout.projectDirectory.file("../../shared/protocol/version.json"))
    sources.set(layout.buildDirectory.dir("generated/protocol/commonMain"))
}

kotlin {
    sourceSets.commonMain { kotlin.srcDir(generateProtocolVersion.flatMap { it.sources }) }
    sourceSets.commonMain.dependencies {
        implementation(projects.data.connection)
        implementation(libs.ktor.client.core)
        implementation(libs.ktor.http)
        implementation(libs.ktor.client.websockets)
        implementation(libs.wire.runtime)
        implementation(libs.inputforms)
    }
    sourceSets.androidMain.dependencies {
        implementation(libs.ktor.client.okhttp)
        implementation(libs.guava)
    }
    sourceSets.iosMain.dependencies { implementation(libs.ktor.client.darwin) }
}
