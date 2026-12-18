package dev.scandrix.jetbrains

import com.google.gson.JsonParser
import com.sun.net.httpserver.HttpServer
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test
import java.net.InetAddress
import java.net.InetSocketAddress
import java.nio.charset.StandardCharsets
import java.util.concurrent.atomic.AtomicInteger

private class FakeSessionClient(
    private val baseUrl: String,
    private var token: String = "initial-access-token"
) : ScanDrixSessionClient {
    var refreshCalls = 0
    override fun effectiveApiBaseUrl(): String = baseUrl
    override fun currentAccessToken(): String? = token
    override fun signInViaPKCE(): String = token
    override fun refreshAccessToken(): String? {
        refreshCalls++
        token = "refreshed-access-token"
        return token
    }
}

class ScanDrixClientContractTest {
    @Test
    fun submitAndStreamReviewMatchesBackendSnakeCaseAndSSEContracts() {
        var capturedCreateBody = ""
        val server = HttpServer.create(InetSocketAddress(InetAddress.getByName("127.0.0.1"), 0), 0)
        val reviewId = "11111111-2222-3333-4444-555555555555"
        val findingId = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

        server.createContext("/v1/ide/reviews") { ex ->
            val path = ex.requestURI.path
            when {
                path == "/v1/ide/reviews" && ex.requestMethod == "POST" -> {
                    capturedCreateBody = ex.requestBody.readBytes().toString(StandardCharsets.UTF_8)
                    val resp = """
                        {"review_id":"$reviewId","status":"QUEUED","hourly_used":1,"hourly_limit":20,"stream_endpoint":"/v1/ide/reviews/$reviewId/stream"}
                    """.trimIndent().toByteArray(StandardCharsets.UTF_8)
                    ex.responseHeaders.add("Content-Type", "application/json")
                    ex.sendResponseHeaders(202, resp.size.toLong())
                    ex.responseBody.use { it.write(resp) }
                }
                path == "/v1/ide/reviews/$reviewId/stream" && ex.requestMethod == "GET" -> {
                    val sse = buildString {
                        append("id: 1-0\n")
                        append("event: progress\n")
                        append("""data: {"stage":"ai_synthesis","message":"Analyzing 1 file(s)","completed_files":0,"total_files":1}""")
                        append("\n\n")
                        append("id: 2-0\n")
                        append("event: finding\n")
                        append(
                            """data: {"id":"$findingId","review_id":"$reviewId","file_path":"src/auth.kt","start_line":14,"end_line":16,"severity":"HIGH","category":"SECURITY","is_nitpick":false,"title":"Hardcoded secret","body_markdown":"Move token to env var.","fix_prompt":"Replace literal token","suggestion":{"before_hash":"deadbeef","replacement":"System.getenv(\"TOKEN\")"}}"""
                        )
                        append("\n\n")
                        append("id: 3-0\n")
                        append("event: warning\n")
                        append("""data: {"message":"Partial analysis warning"}""")
                        append("\n\n")
                        append("id: 4-0\n")
                        append("event: complete\n")
                        append("""data: {"review_id":"$reviewId","status":"COMPLETED","findings_count":1,"nitpicks_count":0,"duration_ms":42}""")
                        append("\n\n")
                    }.toByteArray(StandardCharsets.UTF_8)
                    ex.responseHeaders.add("Content-Type", "text/event-stream")
                    ex.sendResponseHeaders(200, sse.size.toLong())
                    ex.responseBody.use { it.write(sse) }
                }
                else -> {
                    ex.sendResponseHeaders(404, 0)
                    ex.responseBody.close()
                }
            }
        }
        server.start()
        try {
            val baseUrl = "http://127.0.0.1:${server.address.port}"
            val client = ScanDrixClient(FakeSessionClient(baseUrl))
            val prepared = ScanDrixDiffSafety.prepareChangedFilePayload(
                relPath = "src/auth.kt",
                status = "M",
                beforeText = "val x = 1\n",
                afterText = "val x = 2\n",
                untracked = false
            )!!

            val events = mutableListOf<ScanDrixStreamEvent>()
            val gotId = client.submitAndStreamReview(
                repoRemote = "https://github.com/acme/app.git",
                branch = "feat/test",
                baseRef = "main",
                baseSha = "000000",
                headSha = "111111",
                scope = "uncommitted",
                files = listOf(prepared)
            ) { events.add(it) }

            assertEquals(reviewId, gotId)

            val reqJson = JsonParser.parseString(capturedCreateBody).asJsonObject
            assertEquals("https://github.com/acme/app.git", reqJson.get("repo_remote").asString)
            assertEquals("111111", reqJson.get("head_sha").asString)
            assertEquals("uncommitted", reqJson.get("scope").asString)
            val fileObj = reqJson.getAsJsonArray("files").get(0).asJsonObject
            assertEquals("src/auth.kt", fileObj.get("path").asString)
            assertEquals(64, fileObj.get("sha256").asString.length)
            assertTrue(fileObj.get("diff").asString.contains("+val x = 2"))

            assertEquals(4, events.size)
            val findingEvt = events[1] as ScanDrixStreamEvent.Finding
            assertEquals(findingId, findingEvt.finding.id)
            assertEquals("src/auth.kt", findingEvt.finding.filePath)
            assertEquals(14, findingEvt.finding.startLine)
            assertEquals(16, findingEvt.finding.endLine)
            assertEquals("Move token to env var.", findingEvt.finding.bodyMarkdown)
            assertEquals("System.getenv(\"TOKEN\")", findingEvt.finding.suggestedPatch)
            assertEquals("deadbeef", findingEvt.finding.beforeHash)
            assertTrue(events[2] is ScanDrixStreamEvent.Warning)
            val doneEvt = events[3] as ScanDrixStreamEvent.Done
            assertEquals(1, doneEvt.findingsCount)
        } finally {
            server.stop(0)
        }
    }

    @Test
    fun sendFeedbackPostsExpectedEndpointAndRefreshesOn401() {
        val findingId = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
        val attempts = AtomicInteger(0)
        var capturedBody = ""
        val server = HttpServer.create(InetSocketAddress(InetAddress.getByName("127.0.0.1"), 0), 0)
        server.createContext("/v1/ide/findings/$findingId/feedback") { ex ->
            val attempt = attempts.incrementAndGet()
            if (attempt == 1) {
                ex.sendResponseHeaders(401, 0)
                ex.responseBody.close()
                return@createContext
            }
            capturedBody = ex.requestBody.readBytes().toString(StandardCharsets.UTF_8)
            val resp = """{"feedback_id":"fb-1","finding_id":"$findingId","status":"RECORDED"}""".toByteArray(StandardCharsets.UTF_8)
            ex.responseHeaders.add("Content-Type", "application/json")
            ex.sendResponseHeaders(201, resp.size.toLong())
            ex.responseBody.use { it.write(resp) }
        }
        server.start()
        try {
            val auth = FakeSessionClient("http://127.0.0.1:${server.address.port}")
            val client = ScanDrixClient(auth)
            assertTrue(client.sendFeedback(findingId, "incorrect", "False positive on mock"))
            assertEquals(1, auth.refreshCalls)
            val json = JsonParser.parseString(capturedBody).asJsonObject
            assertEquals("incorrect", json.get("reason").asString)
            assertEquals("False positive on mock", json.get("comment").asString)
        } finally {
            server.stop(0)
        }
    }

    @Test
    fun diffSafetyFiltersSecretFilesAndScrubsCredentials() {
        assertTrue(ScanDrixDiffSafety.shouldSkipCandidatePath(".env").first)
        assertTrue(ScanDrixDiffSafety.shouldSkipCandidatePath("../etc/passwd").first)
        assertTrue(ScanDrixDiffSafety.shouldSkipCandidatePath("package-lock.json").first)
        assertFalse(ScanDrixDiffSafety.shouldSkipCandidatePath("src/Main.kt").first)

        val (scrubbed, count) = ScanDrixDiffSafety.scrubSecretsFromText(
            "val url = \"postgres://admin:supersecret@db.internal:5432/prod\""
        )
        assertEquals(1, count)
        assertFalse(scrubbed.contains("supersecret"))
    }
}
