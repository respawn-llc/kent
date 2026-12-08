plugins {
    id("mobile.kmp")
    alias(libs.plugins.metro)
}

kotlin {
    sourceSets.commonMain.dependencies {
        api(projects.domain)
        api(libs.datastore.okio)
        implementation(libs.serialization.json)
    }
    sourceSets.androidMain.dependencies {
        implementation(libs.datastore.tink)
        implementation(libs.tink)
    }
}
