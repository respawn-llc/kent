package sh.kent.mobile.domain

import io.kotest.core.spec.style.FreeSpec
import io.kotest.matchers.shouldBe
import io.ktor.http.URLProtocol

private const val TestPort = 8443

class EndpointTest :
    FreeSpec({
        "a bare address uses encrypted WebSocket transport" {
            val text = "kent.local:$TestPort"
            val draft = requireNotNull(Endpoint.classifyDraft(text))
            draft.text shouldBe text
            val url = requireNotNull(draft.url)
            url.host shouldBe "kent.local"
            url.port shouldBe TestPort
            url.protocol shouldBe URLProtocol.WSS
        }

        "an explicit WebSocket scheme is preserved" {
            requireNotNull(Endpoint.classifyDraft("ws://kent.local:8080")?.url).protocol shouldBe URLProtocol.WS
            requireNotNull(Endpoint.classifyDraft("wss://kent.local:$TestPort")?.url).protocol shouldBe URLProtocol.WSS

            listOf("ws://kent.local:80" to URLProtocol.WS, "wss://kent.local:443" to URLProtocol.WSS)
                .forEach { (text, protocol) ->
                    val url = requireNotNull(Endpoint.classifyDraft(text)?.url)
                    url.protocol shouldBe protocol
                    url.specifiedPort shouldBe protocol.defaultPort
                }
        }

        "ordinary incomplete addresses remain editable exactly as entered" {
            listOf("ws://kent.local:1", "wss://[2001:db8::7]:$TestPort").forEach { address ->
                for (length in 0..address.length) {
                    val prefix = address.take(length)
                    requireNotNull(Endpoint.classifyDraft(prefix)).text shouldBe prefix
                }
            }
            listOf("", "wss:/", "wss://", "kent.local:", "wss://[2001:db8:").forEach { text ->
                val draft = requireNotNull(Endpoint.classifyDraft(text))
                draft.text shouldBe text
                draft.url shouldBe null
            }
        }

        "ordinary invalid host and port drafts remain editable without a connection URL" {
            listOf(
                "bad name", "-invalid.local", "256.0.0.1", "[::::]",
                "localhost:0", "localhost:-1", "localhost:+80", "localhost:8.0",
                "localhost:65536", "localhost: 80", "localhost:80 ",
            ).forEach { text ->
                val draft = requireNotNull(Endpoint.classifyDraft(text))
                draft.text shouldBe text
                draft.url shouldBe null
            }
        }

        "IP literals resolve to the intended authority" {
            requireNotNull(Endpoint.classifyDraft("192.168.1.4")?.url).host shouldBe "192.168.1.4"
            requireNotNull(Endpoint.classifyDraft("::1")?.url).host shouldBe "[::1]"
            requireNotNull(Endpoint.classifyDraft("2001:db8::7")?.url).host shouldBe "[2001:db8::7]"
            val ipv6 = requireNotNull(Endpoint.classifyDraft("wss://[::1]:$TestPort")?.url)
            ipv6.host shouldBe "[::1]"
            ipv6.port shouldBe TestPort
        }

        "complete and malformed user-info are rejected before retention" {
            listOf(
                "wss://qa-user:qa-password@kent.local",
                "qa-user:qa-password@kent.local",
                "wss://qa-user@kent.local",
                "wss://qa-user:qa-password@kent.local:65536",
                "wss:/qa-user:qa-password@kent.local",
                "wss://qa-user:qa-password@",
                "wss://kent.local:qa-password",
                "wss://qa-user%40kent.local",
            ).forEach { text -> Endpoint.classifyDraft(text) shouldBe null }
        }

        "unsupported address components are rejected even if URL parsing would discard them" {
            listOf(
                "https://kent.local", "wss:///kent.local",
                "kent.local/path", "wss://kent.local/path/qa-token",
                "kent.local?token=qa-token", "wss://kent.local?", "wss://kent.local?&&",
                "kent.local#qa-token", "wss://kent.local#", "wss://kent.local\\qa-token",
            ).forEach { text -> Endpoint.classifyDraft(text) shouldBe null }
        }
    })
