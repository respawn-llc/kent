plugins {
    id("mobile.kmp")
    alias(libs.plugins.metro)
}

kotlin {
    sourceSets.commonMain.dependencies {
        api(projects.domain)
        api(libs.flow.savedstate)
        implementation(libs.coroutines)
        implementation(libs.datastore.okio)
        implementation(libs.kermit)
        implementation(libs.kmputils.coroutines)
        implementation(libs.serialization.okio)
    }
    sourceSets.androidMain.dependencies {
        implementation(libs.datastore.tink)
        implementation(libs.tink)
    }
}
