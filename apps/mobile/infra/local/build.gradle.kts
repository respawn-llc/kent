plugins {
    id("mobile.kmp")
    alias(libs.plugins.metro)
}

kotlin {
    sourceSets.commonMain.dependencies {
        api(projects.domain)
        implementation(libs.datastore.okio)
        implementation(libs.kermit)
        implementation(libs.serialization.okio)
    }
    sourceSets.androidMain.dependencies {
        implementation(libs.datastore.tink)
        implementation(libs.tink)
    }
}
