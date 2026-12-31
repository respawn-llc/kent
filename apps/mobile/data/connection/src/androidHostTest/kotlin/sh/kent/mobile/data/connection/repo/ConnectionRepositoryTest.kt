package sh.kent.mobile.data.connection.repo

import io.kotest.core.spec.style.FreeSpec
import io.kotest.matchers.shouldBe
import io.kotest.matchers.types.shouldBeInstanceOf
import pro.respawn.apiresult.ApiResult
import pro.respawn.apiresult.exceptionOrNull
import pro.respawn.apiresult.orThrow
import sh.kent.mobile.data.connection.datasource.ConnectionDataSource
import sh.kent.mobile.domain.ConnectionException
import sh.kent.mobile.domain.ConnectionFailure
import sh.kent.mobile.domain.Endpoint
import sh.kent.mobile.domain.PeerIdentity
import sh.kent.mobile.domain.WebSocketTransport
import sh.kent.mobile.domain.repo.ConnectionRepository

class ConnectionRepositoryTest :
    FreeSpec({
        val endpoint = Endpoint("kent.local", null, WebSocketTransport.Encrypted)
        val peer = PeerIdentity("test-server", "1")

        "connect returns the identity on a successful compatible handshake" {
            connectWith(ApiResult.Success(peer)).connect(endpoint).orThrow() shouldBe peer
        }

        "a claimed successful handshake with an incompatible version is invalid" {
            val result = connectWith(ApiResult.Success(peer.copy(version = "2"))).connect(endpoint)
            result.exceptionOrNull().shouldBeInstanceOf<ConnectionException>().failure shouldBe ConnectionFailure.InvalidResponse
        }

        "a server rejection preserves its required protocol version" {
            val rejection = ConnectionException(ConnectionFailure.VersionMismatch("2"))
            connectWith(ApiResult.Error(rejection)).connect(endpoint).exceptionOrNull() shouldBe rejection
        }
    })

private fun connectWith(result: ApiResult<PeerIdentity>): ConnectionRepository = ConnectionRepositoryImpl(object : ConnectionDataSource {
    override val protocolVersion = "1"

    override suspend fun handshake(endpoint: Endpoint): ApiResult<PeerIdentity> = result
})
