package sh.kent.mobile

import sh.kent.mobile.database.generated.KentDatabase

internal fun databaseFixture(graph: AppGraph, insert: Boolean): List<String> {
    val driver = graph.databases.open(KentDatabase.Schema, "disposable-qa.db")
    try {
        val queries = KentDatabase(driver).fixtureQueries
        if (insert) queries.insertValue("fixture-value")
        return queries.valuesInOrder().executeAsList()
    } finally {
        driver.close()
    }
}
