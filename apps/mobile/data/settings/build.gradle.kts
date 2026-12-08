plugins {
    id("mobile.kmp")
}

kotlin {
    sourceSets.commonMain.dependencies {
        implementation(projects.infra.local)
        implementation(projects.infra.network)
        api(projects.domain)
    }
}
