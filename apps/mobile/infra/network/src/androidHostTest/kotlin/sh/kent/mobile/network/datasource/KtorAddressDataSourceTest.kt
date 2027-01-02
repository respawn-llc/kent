package sh.kent.mobile.network.datasource

import io.kotest.core.spec.style.FreeSpec
import io.kotest.matchers.shouldBe
import io.ktor.http.URLProtocol
import io.ktor.http.encodedPath

private const val TestPort = 8443

class KtorAddressDataSourceTest :
    FreeSpec({
        val parser = KtorAddressDataSource()

        "a bare address uses encrypted WebSocket transport" {
            val url = requireNotNull(parser.parse("kent.local:$TestPort")).toUrl()
            url.host shouldBe "kent.local"
            url.port shouldBe TestPort
            url.protocol shouldBe URLProtocol.WSS
        }

        "an explicit WebSocket scheme is preserved" {
            requireNotNull(parser.parse("ws://kent.local:8080")).toUrl().protocol shouldBe URLProtocol.WS
            requireNotNull(parser.parse("wss://kent.local:$TestPort")).toUrl().protocol shouldBe URLProtocol.WSS

            listOf("ws://kent.local:80" to URLProtocol.WS, "wss://kent.local:443" to URLProtocol.WSS)
                .forEach { (text, protocol) ->
                    val url = requireNotNull(parser.parse(text)).toUrl()
                    url.protocol shouldBe protocol
                    url.specifiedPort shouldBe protocol.defaultPort
                }
        }

        "padding and an optional rpc path resolve to the same connection target" {
            listOf("localhost:80", "ws://kent.local:8080", "wss://[::1]:$TestPort", "2001:db8::7").forEach { address ->
                val target = requireNotNull(parser.parse(address))
                target.toUrl().encodedPath shouldBe "/rpc"
                listOf("$address ", "$address/rpc", "\t $address/rpc \n").forEach { text ->
                    parser.parse(text) shouldBe target
                }
            }
        }

        "incomplete addresses are rejected" {
            val partialPaths = listOf("/", "/r", "/rp").map { "  ws://kent.local:8080$it" }
            (listOf("", "wss:/", "wss://", "kent.local:", "wss://[2001:db8:") + partialPaths).forEach { text ->
                parser.parse(text) shouldBe null
            }
        }

        "invalid hosts and ports are rejected" {
            listOf(
                "bad name", "-invalid.local", "256.0.0.1", "127.1", "01.2.3.4", "[::::]", "[192.168.1.4]", "[192.168.1.4::]",
                "localhost:0", "localhost:-1", "localhost:+80", "localhost:8.0",
                "localhost:65536", "localhost: 80", "localhost:80 /rpc",
            ).forEach { text ->
                parser.parse(text) shouldBe null
            }
        }

        "IP literals resolve to the intended authority" {
            requireNotNull(parser.parse("192.168.1.4")).toUrl().host shouldBe "192.168.1.4"
            requireNotNull(parser.parse("::1")).toUrl().host shouldBe "[::1]"
            requireNotNull(parser.parse("2001:db8::7")).toUrl().host shouldBe "[2001:db8::7]"
            requireNotNull(parser.parse("[::ffff:192.168.1.4]")).toUrl().host shouldBe "[::ffff:192.168.1.4]"
            val ipv6 = requireNotNull(parser.parse("wss://[::1]:$TestPort")).toUrl()
            ipv6.host shouldBe "[::1]"
            ipv6.port shouldBe TestPort
        }

        "complete and malformed user info are rejected" {
            requireNotNull(parser.parse("wss://qa-user")).host shouldBe "qa-user"
            listOf(
                "wss://qa-user:qa-password@kent.local",
                "qa-user:qa-password@kent.local",
                "wss://qa-user@kent.local",
                "wss://qa-user:qa-password@kent.local:65536",
                "wss:/qa-user:qa-password@kent.local",
                "wss://qa-user:qa-password@",
                "wss://kent.local:qa-password",
                "wss://qa-user%40kent.local",
                " wss://qa-user:qa-password@kent.local/rpc ",
                " wss://qa-user:qa-password@/rpc ",
            ).forEach { text -> parser.parse(text) shouldBe null }
        }

        "unsupported address components are rejected even if URL parsing would discard them" {
            listOf(
                "https://kent.local", "wss:///kent.local",
                "kent.local/path", "wss://kent.local/path/qa-token",
                "kent.local?token=qa-token", "wss://kent.local?", "wss://kent.local?&&",
                "kent.local#qa-token", "wss://kent.local#", "wss://kent.local\\qa-token",
                " https://kent.local/rpc ", " wss:///rpc ",
                " kent.local/RPC ", " kent.local/rpc/ ", " kent.local//rpc ",
                " kent.local/rpc?token=qa-token ", " kent.local/rpc#qa-token ",
            ).forEach { text -> parser.parse(text) shouldBe null }
        }
    })
