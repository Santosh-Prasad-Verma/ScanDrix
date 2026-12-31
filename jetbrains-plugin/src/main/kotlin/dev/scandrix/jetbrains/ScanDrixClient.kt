package dev.scandrix.jetbrains

import com.google.gson.JsonArray
import com.google.gson.JsonObject
import com.google.gson.JsonParser
import java.io.BufferedReader
import java.io.IOException
import java.io.InputStreamReader
import java.net.URI
import java.net.URLEncoder
import java.net.http.HttpClient
import java.net.http.HttpRequest
import java.net.http.HttpResponse
import java.nio.charset.StandardCharsets
import java.time.Duration
import java.util.UUID
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicLong

interface ScanDrixSessionClient {
    fun effectiveApiBaseUrl(): String
    fun currentAccessToken(): String?
    fun signInViaPKCE(): String
    fun refreshAccessToken(): String?
}

data class ChangedFilePayload(
    val path: String,
    val status: String,
    val sha256: String,
    val diff: String,
    val untracked: Boolean = false,
    val beforeSnippet: String = "",
    val afterSnippet: String = ""
)

data class ScanDrixFinding(
    val id: String,
    val reviewId: String,
    val filePath: String,
    val startLine: Int,
    val endLine: Int,
    val severity: String,
    val category: String = "Code Quality",
    val isNitpick: Boolean = false,
    val title: String,
    val bodyMarkdown: String,
    val fixPrompt: String = "",
    val suggestedPatch: String = "",
    val beforeHash: String = ""
)

sealed interface ScanDrixStreamEvent {
    data class Finding(val finding: ScanDrixFinding) : ScanDrixStreamEvent
    data class Progress(val stage: String, val message: String, val completedFiles: Int = 0, val totalFiles: Int = 0) : ScanDrixStreamEvent
    data class Warning(val message: String) : ScanDrixStreamEvent
    data class Done(val summary: String, val findingsCount: Int = 0, val nitpicksCount: Int = 0) : ScanDrixStreamEvent
    data class Error(val message: String) : ScanDrixStreamEvent
}

class ScanDrixClient(private val auth: ScanDrixSessionClient) {
    private val http = HttpClient.newBuilder().connectTimeout(Duration.ofSeconds(15)).build()
    private val sseIdleTimeoutNanos = TimeUnit.SECONDS.toNanos(90)

    fun submitAndStreamReview(
        repoRemote: String,
        branch: String,
        baseRef: String,
        baseSha: String,
        headSha: String,
        scope: String,
        files: List<ChangedFilePayload>,
        onEvent: (ScanDrixStreamEvent) -> Unit
    ): String {
        val baseUrl = auth.effectiveApiBaseUrl().trimEnd('/')
        var tok = auth.currentAccessToken() ?: auth.signInViaPKCE()

        val filesArr = JsonArray()
        for (f in files) {
            filesArr.add(JsonObject().apply {
                addProperty("path", f.path)
                addProperty("status", f.status)
                addProperty("sha256", f.sha256)
                addProperty("diff", f.diff)
                addProperty("untracked", f.untracked)
                if (f.beforeSnippet.isNotEmpty()) addProperty("before_snippet", f.beforeSnippet)
                if (f.afterSnippet.isNotEmpty()) addProperty("after_snippet", f.afterSnippet)
            })
        }
        val payload = JsonObject().apply {
            addProperty("repo_remote", repoRemote)
            addProperty("branch", branch)
            addProperty("base_ref", baseRef)
            addProperty("base_sha", baseSha)
            addProperty("head_sha", headSha)
            addProperty("scope", scope)
            add("files", filesArr)
        }.toString()

        if (payload.toByteArray(StandardCharsets.UTF_8).size > ScanDrixDiffSafety.MAX_TOTAL_PAYLOAD_BYTES) {
            error("Review payload exceeds maximum upload size (${ScanDrixDiffSafety.MAX_TOTAL_PAYLOAD_BYTES} bytes)")
        }

        val idemKey = UUID.randomUUID().toString()
        fun sendCreate(bearer: String): HttpResponse<String> {
            val req = HttpRequest.newBuilder(URI.create("$baseUrl/v1/ide/reviews"))
                .header("Authorization", "Bearer $bearer")
                .header("Content-Type", "application/json")
                .header("Idempotency-Key", idemKey)
                .timeout(Duration.ofSeconds(30))
                .POST(HttpRequest.BodyPublishers.ofString(payload))
                .build()
            return http.send(req, HttpResponse.BodyHandlers.ofString())
        }

        var createResp = sendCreate(tok)
        if (createResp.statusCode() == 401) {
            tok = auth.refreshAccessToken() ?: auth.signInViaPKCE()
            createResp = sendCreate(tok)
        }
        if (createResp.statusCode() !in 200..299) {
            error("ScanDrix review submission failed (HTTP ${createResp.statusCode()}): ${createResp.body().take(300)}")
        }
        val createJson = JsonParser.parseString(createResp.body()).asJsonObject
        val reviewId = createJson.get("review_id")?.takeIf { !it.isJsonNull }?.asString
            ?: error("Missing review_id in /v1/ide/reviews response")

        var lastEventId: String? = null
        var finished = false
        var attempts = 0
        while (!finished && attempts < 3) {
            attempts++
            val encodedReviewId = URLEncoder.encode(reviewId, StandardCharsets.UTF_8)
            val reqBuilder = HttpRequest.newBuilder(URI.create("$baseUrl/v1/ide/reviews/$encodedReviewId/stream"))
                .header("Authorization", "Bearer $tok")
                .header("Accept", "text/event-stream")
                .timeout(Duration.ofMinutes(10))
                .GET()
            if (!lastEventId.isNullOrBlank()) {
                reqBuilder.header("Last-Event-ID", lastEventId)
            }
            val streamResp = http.send(reqBuilder.build(), HttpResponse.BodyHandlers.ofInputStream())
            if (streamResp.statusCode() == 401) {
                streamResp.body().close()
                tok = auth.refreshAccessToken() ?: break
                continue
            }
            if (streamResp.statusCode() !in 200..299) {
                streamResp.body().close()
                onEvent(ScanDrixStreamEvent.Error("SSE stream failed (HTTP ${streamResp.statusCode()})"))
                break
            }
            val bodyStream = streamResp.body()
            val lastActivityNanos = AtomicLong(System.nanoTime())
            val timedOut = AtomicBoolean(false)
            val watchdog = Executors.newSingleThreadScheduledExecutor { r ->
                Thread(r, "scandrix-sse-idle-watchdog").apply { isDaemon = true }
            }
            watchdog.scheduleAtFixedRate({
                if (System.nanoTime() - lastActivityNanos.get() > sseIdleTimeoutNanos) {
                    if (timedOut.compareAndSet(false, true)) {
                        runCatching { bodyStream.close() }
                    }
                }
            }, 5, 5, TimeUnit.SECONDS)
            try {
                BufferedReader(InputStreamReader(bodyStream, StandardCharsets.UTF_8)).use { reader ->
                    var currentEventType = "message"
                    val dataLines = mutableListOf<String>()

                    fun flushBlock() {
                        if (dataLines.isEmpty()) {
                            currentEventType = "message"
                            return
                        }
                        val rawData = dataLines.joinToString("\n")
                        dataLines.clear()
                        val evType = currentEventType
                        currentEventType = "message"

                        val parsedEvent = parseSsePayload(reviewId, evType, rawData)
                        if (parsedEvent != null) {
                            onEvent(parsedEvent)
                            if (parsedEvent is ScanDrixStreamEvent.Done || parsedEvent is ScanDrixStreamEvent.Error) {
                                finished = true
                            }
                        }
                    }

                    var line: String?
                    while (reader.readLine().also { line = it } != null) {
                        lastActivityNanos.set(System.nanoTime())
                        val rawLine = line.orEmpty()
                        when {
                            rawLine.isEmpty() -> {
                                flushBlock()
                                if (finished) break
                            }
                            rawLine.startsWith(":") -> {
                                // SSE comment heartbeat; activity timestamp already refreshed.
                            }
                            rawLine.startsWith("id:") -> lastEventId = rawLine.removePrefix("id:").trim()
                            rawLine.startsWith("event:") -> currentEventType = rawLine.removePrefix("event:").trim()
                            rawLine.startsWith("data:") -> dataLines.add(rawLine.removePrefix("data:").trimStart())
                        }
                    }
                    if (!finished && !timedOut.get() && dataLines.isNotEmpty()) {
                        flushBlock()
                    }
                }
            } catch (ex: IOException) {
                if (timedOut.get()) {
                    finished = true
                    onEvent(ScanDrixStreamEvent.Error("SSE stream timed out waiting for server events"))
                } else {
                    throw ex
                }
            } finally {
                watchdog.shutdownNow()
                runCatching { bodyStream.close() }
            }
            if (timedOut.get() && !finished) {
                finished = true
                onEvent(ScanDrixStreamEvent.Error("SSE stream timed out waiting for server events"))
            }
            if (!finished) {
                Thread.sleep(500)
            }
        }
        return reviewId
    }

    fun sendFeedback(findingId: String, reason: String, comment: String = ""): Boolean {
        val cleanReason = reason.trim()
        require(cleanReason in setOf("incorrect", "wrong_lines", "not_helpful", "other")) {
            "reason must be one of: incorrect, wrong_lines, not_helpful, other"
        }
        val baseUrl = auth.effectiveApiBaseUrl().trimEnd('/')
        var tok = auth.currentAccessToken() ?: return false
        val body = JsonObject().apply {
            addProperty("reason", cleanReason)
            if (comment.isNotBlank()) addProperty("comment", comment.trim().take(2000))
        }.toString()

        val encodedFindingId = URLEncoder.encode(findingId, StandardCharsets.UTF_8)
        fun post(bearer: String): HttpResponse<String> {
            val req = HttpRequest.newBuilder(URI.create("$baseUrl/v1/ide/findings/$encodedFindingId/feedback"))
                .header("Authorization", "Bearer $bearer")
                .header("Content-Type", "application/json")
                .timeout(Duration.ofSeconds(15))
                .POST(HttpRequest.BodyPublishers.ofString(body))
                .build()
            return http.send(req, HttpResponse.BodyHandlers.ofString())
        }

        var resp = post(tok)
        if (resp.statusCode() == 401) {
            tok = auth.refreshAccessToken() ?: return false
            resp = post(tok)
        }
        return resp.statusCode() in 200..299
    }

    internal fun parseSsePayload(reviewId: String, eventType: String, raw: String): ScanDrixStreamEvent? {
        if (raw.isBlank()) return null
        return runCatching {
            val obj = JsonParser.parseString(raw).asJsonObject
            val type = obj.get("type")?.takeIf { !it.isJsonNull }?.asString ?: eventType
            when (type) {
                "finding" -> {
                    val fObj = obj.getAsJsonObject("finding") ?: obj
                    val id = fObj.str("id") ?: UUID.randomUUID().toString()
                    val parsedReviewId = fObj.str("review_id") ?: reviewId
                    val filePath = fObj.str("file_path") ?: ""
                    val startLine = fObj.intOr("start_line", 1)
                    val endLine = fObj.intOr("end_line", startLine)
                    val sev = (fObj.str("severity") ?: "MEDIUM").uppercase()
                    val category = fObj.str("category") ?: "Code Quality"
                    val isNitpick = fObj.boolOr("is_nitpick", false)
                    val title = fObj.str("title") ?: "Review Finding"
                    val bodyMarkdown = fObj.str("body_markdown") ?: ""
                    val fixPrompt = fObj.str("fix_prompt") ?: ""
                    val suggestionObj = fObj.get("suggestion")?.takeIf { it.isJsonObject }?.asJsonObject
                    val patch = suggestionObj?.str("replacement") ?: ""
                    val beforeHash = suggestionObj?.str("before_hash") ?: ""
                    ScanDrixStreamEvent.Finding(
                        ScanDrixFinding(
                            id = id,
                            reviewId = parsedReviewId,
                            filePath = filePath,
                            startLine = startLine,
                            endLine = endLine,
                            severity = sev,
                            category = category,
                            isNitpick = isNitpick,
                            title = title,
                            bodyMarkdown = bodyMarkdown,
                            fixPrompt = fixPrompt,
                            suggestedPatch = patch,
                            beforeHash = beforeHash
                        )
                    )
                }
                "progress" -> ScanDrixStreamEvent.Progress(
                    stage = obj.str("stage") ?: "analyzing",
                    message = obj.str("message") ?: "",
                    completedFiles = obj.intOr("completed_files", 0),
                    totalFiles = obj.intOr("total_files", 0)
                )
                "warning" -> ScanDrixStreamEvent.Warning(obj.str("message") ?: "Review warning")
                "complete" -> {
                    val findingsCount = obj.intOr("findings_count", 0)
                    val nitpicksCount = obj.intOr("nitpicks_count", 0)
                    val status = obj.str("status") ?: "COMPLETED"
                    ScanDrixStreamEvent.Done(
                        summary = "$status ($findingsCount issue(s), $nitpicksCount nitpick(s))",
                        findingsCount = findingsCount,
                        nitpicksCount = nitpicksCount
                    )
                }
                "error" -> ScanDrixStreamEvent.Error(
                    obj.str("message") ?: obj.str("error") ?: "Review failed"
                )
                else -> ScanDrixStreamEvent.Progress(type, obj.str("message") ?: type)
            }
        }.getOrNull()
    }

    private fun JsonObject.str(key: String): String? =
        get(key)?.takeIf { !it.isJsonNull && it.isJsonPrimitive }?.asString

    private fun JsonObject.intOr(key: String, defaultValue: Int): Int =
        get(key)?.takeIf { !it.isJsonNull && it.isJsonPrimitive }?.asInt ?: defaultValue

    private fun JsonObject.boolOr(key: String, defaultValue: Boolean): Boolean =
        get(key)?.takeIf { !it.isJsonNull && it.isJsonPrimitive }?.asBoolean ?: defaultValue
}
