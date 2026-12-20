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
        api(projects.domain)
        api(libs.ktor.client.core)
        implementation(libs.ktor.client.websockets)
        implementation(libs.wire.runtime)
        api(libs.apiresult)
    }
    sourceSets.androidMain.dependencies { implementation(libs.ktor.client.okhttp) }
    sourceSets.iosMain.dependencies { implementation(libs.ktor.client.darwin) }
}
