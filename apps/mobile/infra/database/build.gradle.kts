plugins {
    id("mobile.sqldelight")
}

sqldelight {
    databases {
        create("KentDatabase") {
            packageName.set("sh.kent.mobile.database.generated")
        }
    }
}
