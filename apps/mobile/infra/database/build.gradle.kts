plugins {
    id("mobile.sqldelight")
    alias(libs.plugins.metro)
}

kotlin {
    sourceSets.commonMain.dependencies {
        implementation(projects.infra.local)
        implementation(libs.sqldelight.androidx.driver)
        implementation(libs.sqlite.bundled)
    }
}

sqldelight {
    linkSqlite.set(false)
    databases {
        create("KentDatabase") {
            packageName.set("sh.kent.mobile.database.generated")
            generateAsync.set(true)
        }
    }
}
