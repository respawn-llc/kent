package sh.kent.mobile.local

import sh.kent.mobile.domain.PrivateStores

expect fun privateStores(directory: String): PrivateStores
