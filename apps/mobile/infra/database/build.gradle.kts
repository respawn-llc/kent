plugins {
    id("mobile.kmp")
    alias(libs.plugins.sqldelight)
}

sqldelight {
    databases {
        create("KentDatabase") {
            packageName.set("sh.kent.mobile.database.generated")
        }
    }
}

kotlin {
    sourceSets.commonMain.dependencies { api(libs.sqldelight.runtime) }
    sourceSets.androidMain.dependencies { implementation(libs.sqldelight.android) }
    sourceSets.iosMain.dependencies { implementation(libs.sqldelight.native) }
}
