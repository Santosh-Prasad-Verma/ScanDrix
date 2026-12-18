package dev.scandrix.jetbrains

import com.intellij.openapi.application.ApplicationManager
import com.intellij.openapi.components.Service
import com.intellij.openapi.fileEditor.OpenFileDescriptor
import com.intellij.openapi.project.Project
import com.intellij.openapi.vfs.LocalFileSystem
import com.intellij.openapi.wm.ToolWindow
import com.intellij.openapi.wm.ToolWindowFactory
import com.intellij.ui.components.JBLabel
import com.intellij.ui.components.JBList
import com.intellij.ui.components.JBScrollPane
import com.intellij.ui.content.ContentFactory
import git4idea.repo.GitRepositoryManager
import java.awt.BorderLayout
import java.awt.FlowLayout
import java.awt.event.MouseAdapter
import java.awt.event.MouseEvent
import java.io.File
import javax.swing.DefaultListModel
import javax.swing.JButton
import javax.swing.JPanel
import javax.swing.ListSelectionModel

@Service(Service.Level.PROJECT)
class ScanDrixFindingsService(private val project: Project) {
    private val model = DefaultListModel<ScanDrixFinding>()
    private val statusLabel = JBLabel("Run ScanDrix: Review Changes from Tools or Git Commit menu.").apply {
        putClientProperty("html.disable", true)
    }
    private var currentReviewId: String? = null

    fun model(): DefaultListModel<ScanDrixFinding> = model
    fun statusLabel(): JBLabel = statusLabel

    fun clearForReview() {
        ApplicationManager.getApplication().invokeLater {
            model.clear()
            statusLabel.text = "Scanning uncommitted changes..."
        }
    }

    fun setStatus(text: String) {
        ApplicationManager.getApplication().invokeLater {
            statusLabel.text = text
        }
    }

    fun addFinding(finding: ScanDrixFinding) {
        ApplicationManager.getApplication().invokeLater {
            currentReviewId = finding.reviewId
            model.addElement(finding)
            statusLabel.text = "Review ${finding.reviewId}: ${model.size} finding(s)"
        }
    }

    fun removeFinding(idx: Int) {
        ApplicationManager.getApplication().invokeLater {
            if (idx in 0 until model.size) {
                model.remove(idx)
            }
        }
    }

    fun openFindingLocation(finding: ScanDrixFinding) {
        val repoRoot = GitRepositoryManager.getInstance(project).repositories.firstOrNull()?.root?.path
            ?: project.basePath
            ?: return
        val canonicalRoot = File(repoRoot).canonicalFile.toPath()
        val canonicalTarget = File(repoRoot, finding.filePath).canonicalFile.toPath()
        if (!canonicalTarget.startsWith(canonicalRoot)) {
            setStatus("Blocked unsafe finding path outside repository root.")
            return
        }
        val vf = LocalFileSystem.getInstance().refreshAndFindFileByIoFile(canonicalTarget.toFile()) ?: return
        OpenFileDescriptor(project, vf, maxOf(0, finding.startLine - 1), 0).navigate(true)
    }
}

class ScanDrixToolWindowFactory : ToolWindowFactory {
    override fun createToolWindowContent(project: Project, toolWindow: ToolWindow) {
        val svc = project.getService(ScanDrixFindingsService::class.java)
        val list = JBList(svc.model()).apply {
            selectionMode = ListSelectionModel.SINGLE_SELECTION
            setCellRenderer { _, value, _, isSelected, _ ->
                JBLabel("[${value.severity}] ${value.filePath}:${value.startLine} — ${value.title}").apply {
                    putClientProperty("html.disable", true)
                    isOpaque = isSelected
                }
            }
            addMouseListener(object : MouseAdapter() {
                override fun mouseClicked(e: MouseEvent) {
                    if (e.clickCount == 2) {
                        val sel = selectedValue ?: return
                        svc.openFindingLocation(sel)
                    }
                }
            })
        }

        val notHelpfulBtn = JButton("Not Helpful").apply {
            addActionListener {
                val sel = list.selectedValue ?: return@addActionListener
                ApplicationManager.getApplication().executeOnPooledThread {
                    val auth = ApplicationManager.getApplication().getService(ScanDrixAuthService::class.java)
                    if (ScanDrixClient(auth).sendFeedback(sel.id, "not_helpful")) {
                        svc.setStatus("Marked finding ${sel.id} not helpful.")
                    } else {
                        svc.setStatus("Failed submitting feedback for finding ${sel.id}.")
                    }
                }
            }
        }
        val dismissBtn = JButton("Dismiss (False Positive)").apply {
            addActionListener {
                val idx = list.selectedIndex
                val sel = list.selectedValue ?: return@addActionListener
                ApplicationManager.getApplication().executeOnPooledThread {
                    val auth = ApplicationManager.getApplication().getService(ScanDrixAuthService::class.java)
                    if (ScanDrixClient(auth).sendFeedback(sel.id, "incorrect")) {
                        svc.removeFinding(idx)
                        svc.setStatus("Dismissed finding ${sel.id} as incorrect.")
                    } else {
                        svc.setStatus("Failed dismissing finding ${sel.id}.")
                    }
                }
            }
        }
        val signOutBtn = JButton("Sign Out").apply {
            addActionListener {
                ApplicationManager.getApplication().getService(ScanDrixAuthService::class.java).signOut()
                svc.setStatus("Signed out from ScanDrix JetBrains credentials.")
            }
        }

        val header = JPanel(BorderLayout()).apply {
            add(svc.statusLabel(), BorderLayout.CENTER)
            val actions = JPanel(FlowLayout(FlowLayout.RIGHT)).apply {
                add(notHelpfulBtn)
                add(dismissBtn)
                add(signOutBtn)
            }
            add(actions, BorderLayout.EAST)
        }

        val panel = JPanel(BorderLayout()).apply {
            add(header, BorderLayout.NORTH)
            add(JBScrollPane(list), BorderLayout.CENTER)
        }

        val content = ContentFactory.getInstance().createContent(panel, "", false)
        toolWindow.contentManager.addContent(content)
    }
}
