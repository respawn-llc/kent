plugins {
    id("mobile.feature")
}

kotlin {
    sourceSets.commonMain.dependencies {
        api(projects.domain)
        api(projects.arch)
    }
}
