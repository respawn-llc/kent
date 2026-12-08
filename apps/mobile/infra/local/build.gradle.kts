plugins {
    id("mobile.kmp")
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
