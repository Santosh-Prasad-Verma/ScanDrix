package dev.scandrix.jetbrains

import com.intellij.notification.NotificationGroupManager
import com.intellij.notification.NotificationType
import com.intellij.openapi.actionSystem.AnAction
import com.intellij.openapi.actionSystem.AnActionEvent
import com.intellij.openapi.application.ApplicationManager
import com.intellij.openapi.progress.ProgressIndicator
import com.intellij.openapi.progress.Task
import com.intellij.openapi.vcs.changes.ChangeListManager
import com.intellij.openapi.vfs.VfsUtilCore
import com.intellij.openapi.wm.ToolWindowManager
import git4idea.repo.GitRepositoryManager
import java.io.File
import java.nio.charset.StandardCharsets

class ScanDrixReviewAction : AnAction() {
    override fun actionPerformed(e: AnActionEvent) {
        val project = e.project ?: return
        val auth = ApplicationManager.getApplication().getService(ScanDrixAuthService::class.java)
        val client = ScanDrixClient(auth)
        val findingsSvc = project.getService(ScanDrixFindingsService::class.java)

        ApplicationManager.getApplication().invokeLater {
            ToolWindowManager.getInstance(project).getToolWindow("ScanDrix Review")?.show()
        }
        findingsSvc.clearForReview()

        object : Task.Backgroundable(project, "Running ScanDrix IDE Code Review...", true) {
            override fun run(indicator: ProgressIndicator) {
                val repo = GitRepositoryManager.getInstance(project).repositories.firstOrNull()
                val rootPath = repo?.root?.path?.trimEnd('/') ?: project.basePath.orEmpty().trimEnd('/')
                val branch = repo?.currentBranchName ?: "main"
                val headSha = repo?.currentRevision ?: "HEAD"
                val baseRef = repo?.currentBranch?.findTrackedBranch(repo)?.nameForRemoteOperations ?: branch
                val repoRemote = repo?.remotes?.firstOrNull()?.firstUrl ?: project.name
                val changes = ChangeListManager.getInstance(project).allChanges

                var totalPayloadBytes = 0
                val files = mutableListOf<ChangedFilePayload>()
                for (ch in changes) {
                    if (files.size >= 50) break
                    val beforePath = ch.beforeRevision?.file?.path
                    val beforeText = runCatching { ch.beforeRevision?.content.orEmpty() }.getOrDefault("")
                    val vf = ch.virtualFile

                    val prepared: ChangedFilePayload? = if (vf == null && beforePath != null) {
                        val relDel = beforePath.removePrefix("$rootPath/").replace('\\', '/').trimStart('/')
                        ScanDrixDiffSafety.prepareChangedFilePayload(
                            relPath = relDel,
                            status = "D",
                            beforeText = beforeText,
                            afterText = "",
                            untracked = false
                        )
                    } else if (vf != null && !vf.fileType.isBinary) {
                        val f = File(vf.path)
                        if (f.exists() && f.length() <= ScanDrixDiffSafety.MAX_FILE_BYTES) {
                            val rawBytes = runCatching { f.readBytes() }.getOrNull()
                            if (rawBytes != null && !ScanDrixDiffSafety.looksBinaryContent(rawBytes)) {
                                val afterText = String(rawBytes, StandardCharsets.UTF_8)
                                val relPath = (repo?.root?.let { VfsUtilCore.getRelativePath(vf, it, '/') }
                                    ?: vf.path.removePrefix("$rootPath/")).replace('\\', '/').trimStart('/')
                                val relBefore = beforePath?.removePrefix("$rootPath/")?.replace('\\', '/')?.trimStart('/')
                                val status = when {
                                    ch.beforeRevision == null -> "U"
                                    relBefore != null && relBefore != relPath -> "R"
                                    else -> "M"
                                }
                                ScanDrixDiffSafety.prepareChangedFilePayload(
                                    relPath = relPath,
                                    status = status,
                                    beforeText = beforeText,
                                    afterText = afterText,
                                    untracked = (status == "U")
                                )
                            } else {
                                null
                            }
                        } else {
                            null
                        }
                    } else {
                        null
                    }

                    if (prepared != null) {
                        val approxBytes = prepared.diff.toByteArray(StandardCharsets.UTF_8).size +
                            prepared.beforeSnippet.toByteArray(StandardCharsets.UTF_8).size +
                            prepared.afterSnippet.toByteArray(StandardCharsets.UTF_8).size
                        if (totalPayloadBytes + approxBytes > ScanDrixDiffSafety.MAX_TOTAL_PAYLOAD_BYTES) {
                            continue
                        }
                        totalPayloadBytes += approxBytes
                        files.add(prepared)
                    }
                }

                if (files.isEmpty()) {
                    findingsSvc.setStatus("No reviewable uncommitted text changes found.")
                    notify(project, "ScanDrix: No reviewable uncommitted changes found.", NotificationType.INFORMATION)
                    return
                }

                try {
                    var findingsCount = 0
                    val reviewId = client.submitAndStreamReview(
                        repoRemote = repoRemote,
                        branch = branch,
                        baseRef = baseRef,
                        baseSha = headSha,
                        headSha = headSha,
                        scope = "uncommitted",
                        files = files
                    ) { evt ->
                        when (evt) {
                            is ScanDrixStreamEvent.Finding -> {
                                findingsCount++
                                findingsSvc.addFinding(evt.finding)
                            }
                            is ScanDrixStreamEvent.Progress -> {
                                indicator.text2 = evt.message
                                findingsSvc.setStatus("Reviewing (${evt.stage}): ${evt.message}")
                            }
                            is ScanDrixStreamEvent.Warning -> {
                                findingsSvc.setStatus("Warning: ${evt.message}")
                            }
                            is ScanDrixStreamEvent.Done -> {
                                findingsSvc.setStatus("Review complete: ${evt.summary}")
                            }
                            is ScanDrixStreamEvent.Error -> {
                                findingsSvc.setStatus("Review error: ${evt.message}")
                                notify(project, "ScanDrix error: ${evt.message}", NotificationType.ERROR)
                            }
                        }
                    }
                    notify(project, "ScanDrix review $reviewId completed ($findingsCount finding(s) in ScanDrix Review panel).", NotificationType.INFORMATION)
                } catch (ex: Exception) {
                    val msg = ex.message ?: "Review failed"
                    findingsSvc.setStatus("Review failed: $msg")
                    notify(project, "ScanDrix review failed: $msg", NotificationType.ERROR)
                }
            }
        }.queue()
    }

    private fun escapeHtml(raw: String): String =
        raw
            .replace("&", "&amp;")
            .replace("<", "&lt;")
            .replace(">", "&gt;")
            .replace("\"", "&quot;")
            .replace("'", "&#39;")

    private fun notify(project: com.intellij.openapi.project.Project, msg: String, kind: NotificationType) {
        NotificationGroupManager.getInstance()
            .getNotificationGroup("ScanDrix Notifications")
            .createNotification(escapeHtml(msg), kind)
            .notify(project)
    }
}
