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
            val text = "kent.local:$TestPort"
            val draft = requireNotNull(parser.classifyDraft(text))
            draft.text shouldBe text
            val url = requireNotNull(draft.endpoint).toUrl()
            url.host shouldBe "kent.local"
            url.port shouldBe TestPort
            url.protocol shouldBe URLProtocol.WSS
        }

        "an explicit WebSocket scheme is preserved" {
            requireNotNull(parser.classifyDraft("ws://kent.local:8080")?.endpoint).toUrl().protocol shouldBe URLProtocol.WS
            requireNotNull(parser.classifyDraft("wss://kent.local:$TestPort")?.endpoint).toUrl().protocol shouldBe URLProtocol.WSS

            listOf("ws://kent.local:80" to URLProtocol.WS, "wss://kent.local:443" to URLProtocol.WSS)
                .forEach { (text, protocol) ->
                    val url = requireNotNull(parser.classifyDraft(text)?.endpoint).toUrl()
                    url.protocol shouldBe protocol
                    url.specifiedPort shouldBe protocol.defaultPort
                }
        }

        "padding and an optional rpc path resolve to the same connection target" {
            listOf("localhost:80", "ws://kent.local:8080", "wss://[::1]:$TestPort", "2001:db8::7").forEach { address ->
                val target = requireNotNull(parser.classifyDraft(address)?.endpoint)
                target.toUrl().encodedPath shouldBe "/rpc"
                listOf("$address ", "$address/rpc", "\t $address/rpc \n").forEach { text ->
                    val draft = requireNotNull(parser.classifyDraft(text))
                    draft.text shouldBe text
                    draft.endpoint shouldBe target
                }
            }
        }

        "ordinary incomplete addresses remain editable exactly as entered" {
            val paddedAddress = "  ws://kent.local:8080/rpc  "
            listOf("ws://kent.local:1", "wss://[2001:db8::7]:$TestPort", "2001:db8::7", paddedAddress).forEach { address ->
                for (length in 0..address.length) {
                    val prefix = address.take(length)
                    requireNotNull(parser.classifyDraft(prefix)).text shouldBe prefix
                }
            }
            val partialPaths = listOf("/", "/r", "/rp").map { "  ws://kent.local:8080$it" }
            (listOf("", "wss:/", "wss://", "kent.local:", "wss://[2001:db8:") + partialPaths).forEach { text ->
                val draft = requireNotNull(parser.classifyDraft(text))
                draft.text shouldBe text
                draft.endpoint shouldBe null
            }
        }

        "ordinary invalid host and port drafts remain editable without a connection URL" {
            listOf(
                "bad name", "-invalid.local", "256.0.0.1", "127.1", "01.2.3.4", "[::::]", "[192.168.1.4]", "[192.168.1.4::]",
                "localhost:0", "localhost:-1", "localhost:+80", "localhost:8.0",
                "localhost:65536", "localhost: 80", "localhost:80 /rpc",
            ).forEach { text ->
                val draft = requireNotNull(parser.classifyDraft(text))
                draft.text shouldBe text
                draft.endpoint shouldBe null
            }
        }

        "IP literals resolve to the intended authority" {
            requireNotNull(parser.classifyDraft("192.168.1.4")?.endpoint).toUrl().host shouldBe "192.168.1.4"
            requireNotNull(parser.classifyDraft("::1")?.endpoint).toUrl().host shouldBe "[::1]"
            requireNotNull(parser.classifyDraft("2001:db8::7")?.endpoint).toUrl().host shouldBe "[2001:db8::7]"
            requireNotNull(parser.classifyDraft("[::ffff:192.168.1.4]")?.endpoint).toUrl().host shouldBe "[::ffff:192.168.1.4]"
            val ipv6 = requireNotNull(parser.classifyDraft("wss://[::1]:$TestPort")?.endpoint).toUrl()
            ipv6.host shouldBe "[::1]"
            ipv6.port shouldBe TestPort
        }

        "complete and malformed user-info are rejected before retention" {
            val standaloneHost = "wss://qa-user"
            requireNotNull(parser.classifyDraft(standaloneHost)).text shouldBe standaloneHost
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
            ).forEach { text -> parser.classifyDraft(text) shouldBe null }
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
            ).forEach { text -> parser.classifyDraft(text) shouldBe null }
        }
    })
