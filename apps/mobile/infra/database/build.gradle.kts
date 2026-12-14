plugins {
    id("mobile.sqldelight")
    alias(libs.plugins.metro)
}

sqldelight {
    databases {
        create("KentDatabase") {
            packageName.set("sh.kent.mobile.database.generated")
        }
    }
}
