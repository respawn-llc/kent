package sh.kent.mobile.lint

import dev.detekt.api.Config
import dev.detekt.api.RuleName
import dev.detekt.test.lint
import dev.detekt.test.lintWithContext
import dev.detekt.test.utils.createEnvironment
import io.kotest.core.spec.style.StringSpec
import io.kotest.matchers.collections.shouldBeEmpty
import io.kotest.matchers.collections.shouldHaveSize
import io.kotest.matchers.collections.shouldNotBeEmpty

class DataLayerBoundaryTest :
    StringSpec({
        "data code cannot use Android content providers through an import alias" {
            val source = """
                package sh.kent.mobile.data.connection.repo
                import android.content.ContentResolver as Resolver
                class ConnectionDataSource(private val resolver: Resolver)
            """.trimIndent()

            sourceFindings(source).shouldNotBeEmpty()
        }

        "data code cannot use fully qualified iOS storage APIs" {
            sourceFindings(
                """
                package sh.kent.mobile.data.settings
                fun storage() = platform.Foundation.NSFileManager.defaultManager
                """.trimIndent(),
            ).shouldHaveSize(1)
        }

        "Android UI cannot observe settings through a content provider" {
            sourceFindings(
                """
                package sh.kent.mobile
                import android.database.ContentObserver as Observer
                fun clockUri() = android.provider.Settings.System.getUriFor("time_12_24")
                fun observer(value: Observer) = value
                """.trimIndent(),
            ).shouldNotBeEmpty()
        }

        "common features cannot create network clients" {
            sourceFindings(
                """
                package sh.kent.mobile.settings
                fun network() = io.ktor.client.HttpClient()
                """.trimIndent(),
            ).shouldHaveSize(1)
        }

        "iOS UI cannot use Foundation file storage" {
            sourceFindings(
                """
                package sh.kent.mobile
                fun storage() = platform.Foundation.NSFileManager.defaultManager
                """.trimIndent(),
            ).shouldHaveSize(1)
        }

        "domain code cannot depend on platform UI APIs" {
            sourceFindings(
                """
                package sh.kent.mobile.domain
                import android.app.Activity
                import platform.UIKit.UIViewController
                """.trimIndent(),
            ).shouldHaveSize(2)
        }

        "platform UI can use Android and Apple composition APIs" {
            sourceFindings(
                """
                package sh.kent.mobile
                import android.app.Activity
                import android.content.Context
                import platform.Foundation.NSNotificationCenter
                import platform.UIKit.UIViewController
                """.trimIndent(),
            ).shouldBeEmpty()
        }

        "a data source contract cannot expose framework types" {
            sourceFindings(
                """
                package sh.kent.mobile.data.connection.datasource
                interface ConnectionDataSource {
                    fun open(): io.ktor.client.HttpClient
                }
                """.trimIndent(),
            ).shouldHaveSize(1)
        }

        "repository code can depend on a data source contract" {
            sourceFindings(
                """
                package sh.kent.mobile.data.connection.repo
                import sh.kent.mobile.data.connection.datasource.ConnectionDataSource as Source
                class Connection(private val source: Source)
                """.trimIndent(),
            ).shouldBeEmpty()
        }

        "repositories cannot import concrete infrastructure adapters" {
            sourceFindings(
                """
                package sh.kent.mobile.data.connection.repo
                import sh.kent.mobile.network.datasource.WebSocketConnectionDataSource as Source
                class Connection(private val source: Source)
                """.trimIndent(),
            ).shouldNotBeEmpty()
        }

        "native infrastructure can implement data source contracts using Apple APIs" {
            sourceFindings(
                """
                package sh.kent.mobile.network.datasource
                import platform.Foundation.NSURLSession
                import sh.kent.mobile.data.connection.datasource.ConnectionDataSource
                class Connection(private val session: NSURLSession) : ConnectionDataSource
                """.trimIndent(),
            ).shouldBeEmpty()
        }

        "infrastructure cannot implement a repository through an imported alias" {
            sourceFindings(
                """
                package sh.kent.mobile.network
                import sh.kent.mobile.domain.repo.ConnectionRepository as Port
                class Client : Port
                """.trimIndent(),
            ).shouldHaveSize(1)
        }

        "native infrastructure cannot introduce an intermediate repository interface" {
            sourceFindings(
                """
                package sh.kent.mobile.network
                interface ConnectionPort : sh.kent.mobile.domain.repo.ConnectionRepository
                class Client : ConnectionPort
                """.trimIndent(),
            ).shouldHaveSize(1)
        }

        "symbol analysis finds infrastructure repositories inherited indirectly" {
            DataLayerTypes(Config.empty).lintWithContext(
                createEnvironment(),
                """
                package sh.kent.mobile.network
                class Client : ConnectionPort
                interface ConnectionPort : sh.kent.mobile.domain.repo.ConnectionRepository
                """.trimIndent(),
                """
                package sh.kent.mobile.domain.repo
                interface ConnectionRepository
                """.trimIndent(),
            ).shouldHaveSize(1)
        }

        "symbol analysis finds concrete data sources through type aliases" {
            DataLayerTypes(Config.empty).lintWithContext(
                createEnvironment(),
                """
                package sh.kent.mobile.data.connection.repo
                private typealias Source = sh.kent.mobile.data.connection.datasource.WireClient
                class Connection(private val source: Source)
                """.trimIndent(),
                """
                package sh.kent.mobile.data.connection.datasource
                interface ConnectionDataSource
                class WireClient : ConnectionDataSource
                """.trimIndent(),
            ).shouldNotBeEmpty()
        }

        "using an activity context cannot hide access to its content resolver" {
            DataLayerTypes(Config.empty).lintWithContext(
                createEnvironment(),
                """
                package sh.kent.mobile
                import android.content.Context
                fun read(context: Context) = context.contentResolver.query()
                """.trimIndent(),
                """
                package android.content
                class Context(val contentResolver: ContentResolver)
                class ContentResolver { fun query() = Unit }
                """.trimIndent(),
            ).shouldNotBeEmpty()
        }
    })

private fun sourceFindings(source: String) = MobileRuleSet().instance().rules
    .getValue(RuleName("DataLayerBoundary"))(Config.empty).lint(source)
