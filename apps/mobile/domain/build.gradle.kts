plugins {
    id("mobile.kmp")
    alias(libs.plugins.serialization)
}

kotlin {
    sourceSets.commonMain.dependencies {
        implementation(libs.inputforms)
        api(libs.coroutines)
        api(libs.apiresult)
        api(libs.ktor.http)
        api(libs.serialization.json)
    }
    sourceSets.androidMain.dependencies {
        implementation(libs.guava)
    }
}
