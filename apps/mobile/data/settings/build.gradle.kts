plugins {
    id("mobile.kmp")
    alias(libs.plugins.metro)
}

kotlin {
    sourceSets.commonMain.dependencies {
        implementation(projects.arch)
        implementation(projects.infra.local)
        implementation(projects.infra.network)
        api(projects.domain)
    }
}
