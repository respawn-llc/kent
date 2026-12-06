plugins {
    id("mobile.kmp")
}

kotlin {
    sourceSets.commonMain.dependencies {
        implementation(projects.infra.local)
        api(projects.domain)
    }
}
