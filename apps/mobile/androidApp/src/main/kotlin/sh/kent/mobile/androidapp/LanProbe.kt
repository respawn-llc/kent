package sh.kent.mobile.androidapp

import android.Manifest
import android.content.Context
import android.content.pm.PackageManager
import android.net.ConnectivityManager
import android.net.InetAddresses
import android.net.IpPrefix
import android.net.NetworkCapabilities
import android.os.Build
import androidx.annotation.RequiresApi
import androidx.lifecycle.ViewModel
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.receiveAsFlow
import kotlinx.coroutines.withContext
import pro.respawn.apiresult.ApiResult
import sh.kent.mobile.domain.ConnectionProbe
import sh.kent.mobile.domain.Endpoint
import sh.kent.mobile.domain.PeerIdentity
import sh.kent.mobile.domain.ProbeFailure
import java.net.Inet4Address
import java.net.Inet6Address
import java.net.UnknownHostException

internal const val LanPermissionApi = 37
private const val CarrierPrefixLength = 10
private const val UniqueLocalPrefixLength = 7

internal class LanProbe(
    private val context: Context,
    private val client: ConnectionProbe,
    private val io: CoroutineDispatcher = Dispatchers.IO,
    private val main: CoroutineDispatcher = Dispatchers.Main.immediate,
) : ViewModel(),
    ConnectionProbe {
    private val prompts = Channel<Unit>(Channel.CONFLATED)
    val requests = prompts.receiveAsFlow()
    private var pending: CompletableDeferred<Boolean>? = null

    fun onResult(granted: Boolean) {
        pending?.complete(granted)
        pending = null
    }

    override suspend fun test(endpoint: Endpoint): ApiResult<PeerIdentity> {
        if (Build.VERSION.SDK_INT >= LanPermissionApi && context.checkSelfPermission(
                Manifest.permission.ACCESS_LOCAL_NETWORK,
            ) != PackageManager.PERMISSION_GRANTED
        ) {
            val local = try {
                withContext(io) { needsPermission(endpoint.host) }
            } catch (e: UnknownHostException) {
                return ApiResult.Error(ProbeFailure.Unreachable(e))
            }
            if (local && !requestAccess()) return ApiResult.Error(ProbeFailure.LocalAccessDenied())
        }
        currentCoroutineContext().ensureActive()
        return client.test(endpoint)
    }

    @RequiresApi(LanPermissionApi)
    private fun needsPermission(host: String): Boolean {
        val manager = context.getSystemService(ConnectivityManager::class.java)
        val network = manager.activeNetwork ?: return false
        val capabilities = manager.getNetworkCapabilities(network) ?: return false
        if (capabilities.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) || capabilities.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) return false
        if (host.removeSuffix(".").substringAfterLast('.').equals("local", ignoreCase = true)) return true
        val routes = manager.getLinkProperties(network)?.routes.orEmpty()
        return network.getAllByName(host).any { address ->
            address.isLinkLocalAddress || address.isMulticastAddress || when (address) {
                is Inet4Address -> address.isSiteLocalAddress || address.address.all { it == (-1).toByte() } ||
                    IpPrefix(InetAddresses.parseNumericAddress("100.64.0.0"), CarrierPrefixLength).contains(address)
                is Inet6Address -> !address.isLoopbackAddress && (
                    IpPrefix(InetAddresses.parseNumericAddress("fc00::"), UniqueLocalPrefixLength).contains(address) ||
                        routes.any { route -> !route.hasGateway() && !route.isDefaultRoute && route.matches(address) }
                    )
                else -> false
            }
        }
    }

    private suspend fun requestAccess(): Boolean = withContext(main) {
        val result = pending ?: CompletableDeferred<Boolean>().also {
            pending = it
            prompts.send(Unit)
        }
        result.await()
    }
}
