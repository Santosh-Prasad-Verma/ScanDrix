package dev.scandrix.jetbrains

import com.google.gson.JsonObject
import com.google.gson.JsonParser
import com.intellij.credentialStore.CredentialAttributes
import com.intellij.credentialStore.Credentials
import com.intellij.credentialStore.generateServiceName
import com.intellij.ide.BrowserUtil
import com.intellij.ide.passwordSafe.PasswordSafe
import com.intellij.openapi.components.Service
import com.sun.net.httpserver.HttpServer
import java.io.File
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.URI
import java.net.URLEncoder
import java.net.http.HttpClient
import java.net.http.HttpRequest
import java.net.http.HttpResponse
import java.nio.charset.StandardCharsets
import java.security.MessageDigest
import java.security.SecureRandom
import java.time.Duration
import java.util.Base64
import java.util.concurrent.CompletableFuture
import java.util.concurrent.TimeUnit

data class MdmPolicyConfig(
    val enforcedApiUrl: String? = null,
    val enforcedWebUrl: String? = null,
    val requireTls: Boolean = true
)

@Service(Service.Level.APP)
class ScanDrixAuthService : ScanDrixSessionClient {
    private val refreshLock = Any()
    private val http = HttpClient.newBuilder().connectTimeout(Duration.ofSeconds(15)).build()
    private val credAttributes = CredentialAttributes(generateServiceName("ScanDrix", "OAuthTokens"))

    @Volatile
    private var cachedAccessToken: String? = null

    @Volatile
    private var cachedRefreshToken: String? = null

    @Volatile
    private var cachedOrigin: String? = null

    init {
        loadFromPasswordSafe()
    }

    fun loadMdmPolicy(): MdmPolicyConfig {
        val f = File("/etc/scandrix/policy.json")
        if (!f.exists() || !f.isFile) return MdmPolicyConfig()
        return runCatching {
            val obj = JsonParser.parseString(f.readText()).asJsonObject
            MdmPolicyConfig(
                enforcedApiUrl = obj.get("enforced_api_url")?.takeIf { !it.isJsonNull }?.asString?.trim()?.ifEmpty { null },
                enforcedWebUrl = obj.get("enforced_web_url")?.takeIf { !it.isJsonNull }?.asString?.trim()?.ifEmpty { null },
                requireTls = obj.get("require_tls")?.takeIf { !it.isJsonNull }?.asBoolean ?: true
            )
        }.getOrDefault(MdmPolicyConfig())
    }

    private fun isLoopbackHost(host: String): Boolean =
        host == "127.0.0.1" || host == "localhost" || host == "::1" || host == "[::1]"

    private fun validateBaseUrl(raw: String, label: String, requireTls: Boolean): String {
        val clean = raw.trim().trimEnd('/')
        val uri = runCatching { URI.create(clean) }.getOrElse {
            error("Invalid $label URL: malformed URI")
        }
        val scheme = uri.scheme?.lowercase().orEmpty()
        val host = uri.host?.lowercase().orEmpty()
        if (scheme != "https" && scheme != "http") {
            error("Invalid $label URL scheme: only https (or http for loopback) is allowed")
        }
        if (host.isBlank()) {
            error("Invalid $label URL: missing host")
        }
        if (uri.userInfo != null || uri.rawQuery != null || uri.rawFragment != null) {
            error("Invalid $label URL: user info, query strings, and fragments are not permitted")
        }
        if (scheme != "https" && !isLoopbackHost(host)) {
            error(
                if (requireTls) "TLS required: rejecting non-HTTPS $label URL for non-loopback host"
                else "Rejecting non-HTTPS $label URL for non-loopback host"
            )
        }
        return clean
    }

    private fun originOf(url: String): String {
        val uri = URI.create(url)
        val scheme = uri.scheme.lowercase()
        val host = uri.host.lowercase()
        val port = if (uri.port > 0) ":${uri.port}" else ""
        return "$scheme://$host$port"
    }

    override fun effectiveApiBaseUrl(): String {
        val mdm = loadMdmPolicy()
        val raw = mdm.enforcedApiUrl
            ?: System.getenv("SCANDRIX_API_URL")?.trim()?.ifEmpty { null }
            ?: "https://api.scandrix.dev"
        return validateBaseUrl(raw, "API", mdm.requireTls)
    }

    fun effectiveWebBaseUrl(): String {
        val mdm = loadMdmPolicy()
        val raw = mdm.enforcedWebUrl
            ?: System.getenv("SCANDRIX_WEB_URL")?.trim()?.ifEmpty { null }
            ?: "https://app.scandrix.dev"
        return validateBaseUrl(raw, "web", mdm.requireTls)
    }

    override fun currentAccessToken(): String? {
        val currentOrigin = runCatching { originOf(effectiveApiBaseUrl()) }.getOrNull() ?: return null
        if (cachedAccessToken == null || cachedOrigin != currentOrigin) {
            loadFromPasswordSafe()
        }
        return if (cachedOrigin == currentOrigin) cachedAccessToken else null
    }

    private fun clearLocalTokens() {
        synchronized(refreshLock) {
            cachedAccessToken = null
            cachedRefreshToken = null
            cachedOrigin = null
            runCatching { PasswordSafe.instance.set(credAttributes, null) }
        }
    }

    fun signOut() {
        val accessToRevoke: String?
        val refreshToRevoke: String?
        val tokenOrigin: String?
        synchronized(refreshLock) {
            accessToRevoke = cachedAccessToken
            refreshToRevoke = cachedRefreshToken
            tokenOrigin = cachedOrigin
            cachedAccessToken = null
            cachedRefreshToken = null
            cachedOrigin = null
            runCatching { PasswordSafe.instance.set(credAttributes, null) }
        }
        if (accessToRevoke.isNullOrBlank() && refreshToRevoke.isNullOrBlank()) {
            return
        }
        runCatching {
            val baseUrl = effectiveApiBaseUrl()
            if (tokenOrigin != null && tokenOrigin == originOf(baseUrl)) {
                val bodyObj = JsonObject().apply {
                    if (!refreshToRevoke.isNullOrBlank()) {
                        addProperty("refresh_token", refreshToRevoke)
                    }
                }
                val builder = HttpRequest.newBuilder(URI.create("$baseUrl/v1/auth/ide/logout"))
                    .header("Content-Type", "application/json")
                    .timeout(Duration.ofSeconds(5))
                    .POST(HttpRequest.BodyPublishers.ofString(bodyObj.toString()))
                if (!accessToRevoke.isNullOrBlank()) {
                    builder.header("Authorization", "Bearer $accessToRevoke")
                }
                http.send(builder.build(), HttpResponse.BodyHandlers.discarding())
            }
        }
    }

    override fun signInViaPKCE(): String {
        val verifierBytes = ByteArray(32)
        SecureRandom().nextBytes(verifierBytes)
        val verifier = Base64.getUrlEncoder().withoutPadding().encodeToString(verifierBytes)
        val digest = MessageDigest.getInstance("SHA-256").digest(verifier.toByteArray(StandardCharsets.US_ASCII))
        val challenge = Base64.getUrlEncoder().withoutPadding().encodeToString(digest)

        val stateBytes = ByteArray(16)
        SecureRandom().nextBytes(stateBytes)
        val expectedState = Base64.getUrlEncoder().withoutPadding().encodeToString(stateBytes)

        val codeFuture = CompletableFuture<String>()
        val server = HttpServer.create(InetSocketAddress(InetAddress.getByName("127.0.0.1"), 0), 0)
        val redirectUri = "http://127.0.0.1:${server.address.port}/callback"

        server.createContext("/callback") { ex ->
            val query = ex.requestURI.rawQuery.orEmpty().split("&").mapNotNull { kv ->
                val p = kv.split("=", limit = 2)
                if (p.size == 2) p[0] to java.net.URLDecoder.decode(p[1], StandardCharsets.UTF_8) else null
            }.toMap()
            val providedState = query["state"]
            val stateMatches = providedState != null && MessageDigest.isEqual(
                providedState.toByteArray(StandardCharsets.UTF_8),
                expectedState.toByteArray(StandardCharsets.UTF_8)
            )
            if (stateMatches && !query["code"].isNullOrBlank()) {
                val ok = "ScanDrix JetBrains authentication complete. Return to your IDE."
                ex.sendResponseHeaders(200, ok.length.toLong())
                ex.responseBody.use { it.write(ok.toByteArray()) }
                codeFuture.complete(query["code"]!!)
            } else {
                ex.sendResponseHeaders(400, 0)
                ex.responseBody.close()
            }
        }
        server.start()
        try {
            val authUrl = "${effectiveWebBaseUrl()}/auth/ide" +
                "?redirect_uri=${URLEncoder.encode(redirectUri, StandardCharsets.UTF_8)}" +
                "&code_challenge=${URLEncoder.encode(challenge, StandardCharsets.UTF_8)}" +
                "&code_challenge_method=S256&state=${URLEncoder.encode(expectedState, StandardCharsets.UTF_8)}"
            BrowserUtil.browse(authUrl)
            val code = codeFuture.get(3, TimeUnit.MINUTES)
            return exchangeCode(code, verifier, redirectUri)
        } finally {
            server.stop(0)
        }
    }

    private fun exchangeCode(code: String, verifier: String, redirectUri: String): String {
        val baseUrl = effectiveApiBaseUrl()
        val origin = originOf(baseUrl)
        val bodyObj = JsonObject().apply {
            addProperty("code", code)
            addProperty("code_verifier", verifier)
            addProperty("redirect_uri", redirectUri)
        }
        val req = HttpRequest.newBuilder(URI.create("$baseUrl/v1/auth/ide/exchange"))
            .header("Content-Type", "application/json")
            .timeout(Duration.ofSeconds(20))
            .POST(HttpRequest.BodyPublishers.ofString(bodyObj.toString()))
            .build()
        val resp = http.send(req, HttpResponse.BodyHandlers.ofString())
        if (resp.statusCode() !in 200..299) {
            error("ScanDrix OAuth exchange failed (HTTP ${resp.statusCode()})")
        }
        val parsed = JsonParser.parseString(resp.body()).asJsonObject
        val tok = parsed.get("access_token")?.takeIf { !it.isJsonNull }?.asString
            ?: error("Missing access_token in exchange response")
        val ref = parsed.get("refresh_token")?.takeIf { !it.isJsonNull }?.asString
        persistTokens(tok, ref, origin)
        return tok
    }

    override fun refreshAccessToken(): String? = synchronized(refreshLock) {
        val baseUrl = runCatching { effectiveApiBaseUrl() }.getOrNull() ?: return null
        val currentOrigin = originOf(baseUrl)
        if (cachedOrigin != currentOrigin) {
            return null
        }
        val ref = cachedRefreshToken ?: return null
        val bodyObj = JsonObject().apply { addProperty("refresh_token", ref) }
        val req = HttpRequest.newBuilder(URI.create("$baseUrl/v1/auth/ide/refresh"))
            .header("Content-Type", "application/json")
            .timeout(Duration.ofSeconds(20))
            .POST(HttpRequest.BodyPublishers.ofString(bodyObj.toString()))
            .build()
        val resp = runCatching { http.send(req, HttpResponse.BodyHandlers.ofString()) }.getOrNull() ?: return null
        if (resp.statusCode() == 401 || resp.statusCode() == 403) {
            clearLocalTokens()
            return null
        }
        if (resp.statusCode() !in 200..299) {
            return null
        }
        val parsed = runCatching { JsonParser.parseString(resp.body()).asJsonObject }.getOrNull() ?: return null
        val tok = parsed.get("access_token")?.takeIf { !it.isJsonNull }?.asString ?: return null
        val nextRef = parsed.get("refresh_token")?.takeIf { !it.isJsonNull }?.asString ?: ref
        persistTokens(tok, nextRef, currentOrigin)
        return tok
    }

    private fun persistTokens(access: String, refresh: String?, origin: String) {
        synchronized(refreshLock) {
            cachedAccessToken = access
            cachedRefreshToken = refresh
            cachedOrigin = origin
            val payload = JsonObject().apply {
                addProperty("access_token", access)
                if (refresh != null) addProperty("refresh_token", refresh)
                addProperty("origin", origin)
            }.toString()
            runCatching {
                PasswordSafe.instance.set(credAttributes, Credentials("scandrix-jetbrains", payload))
            }
        }
    }

    private fun loadFromPasswordSafe() {
        runCatching {
            val expectedOrigin = originOf(effectiveApiBaseUrl())
            val secret = PasswordSafe.instance.getPassword(credAttributes) ?: return
            val obj = JsonParser.parseString(secret).asJsonObject
            val storedOrigin = obj.get("origin")?.takeIf { !it.isJsonNull }?.asString?.trim()
            if (storedOrigin.isNullOrEmpty() || storedOrigin != expectedOrigin) {
                cachedAccessToken = null
                cachedRefreshToken = null
                cachedOrigin = null
                return
            }
            cachedAccessToken = obj.get("access_token")?.takeIf { !it.isJsonNull }?.asString
            cachedRefreshToken = obj.get("refresh_token")?.takeIf { !it.isJsonNull }?.asString
            cachedOrigin = storedOrigin
        }
    }
}
