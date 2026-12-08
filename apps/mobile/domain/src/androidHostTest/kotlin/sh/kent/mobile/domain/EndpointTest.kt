package sh.kent.mobile.domain

import io.kotest.core.spec.style.FunSpec
import io.kotest.matchers.shouldBe

private const val TestPort = 8443

class EndpointTest :
    FunSpec({
        test("accepts a host and a numeric port for an encrypted connection") {
            val endpoint = requireNotNull(Endpoint.parse("kent.local", TestPort.toString(), TransportSecurity.Encrypted))
            endpoint.host shouldBe "kent.local"
            endpoint.port shouldBe TestPort
            endpoint.security shouldBe TransportSecurity.Encrypted
        }

        test("rejects ports outside the TCP range and non-decimal input") {
            listOf("", "-1", "+80", "0", "65536", "8.0", " 80").forEach { port ->
                Endpoint.parse("localhost", port, TransportSecurity.Encrypted) shouldBe null
            }
        }

        test("accepts only a host or IP literal in the host field") {
            listOf("localhost", "192.168.1.4", "::1", "2001:db8::7").forEach { host ->
                requireNotNull(Endpoint.parse(host, "443", TransportSecurity.Encrypted)).host shouldBe host
            }
            listOf(
                "", "bad name", "https://kent.local", "kent.local/path", "name@kent.local",
                "localhost:443", "kent.local:8443", "::1%1", "256.0.0.1", "::::", "-invalid.local",
            ).forEach { host ->
                Endpoint.parse(host, "443", TransportSecurity.Encrypted) shouldBe null
            }
        }

        test("bracketed IPv6 has the same host as a bare IPv6 literal") {
            requireNotNull(Endpoint.parse("[::1]", "443", TransportSecurity.Encrypted)).host shouldBe "::1"
        }
    })
