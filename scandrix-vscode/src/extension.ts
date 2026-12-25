import { execFile } from 'node:child_process';
import * as path from 'node:path';
import * as vscode from 'vscode';
import { AuthManager } from './auth/authManager';
import { ScanDrixUriHandler } from './auth/uriHandler';
import { getExtensionSettings } from './config/settings';
import { collectDiffBundle } from './git/diffCollector';
import { GitBridge } from './git/gitBridge';
import { extractTicketRefs, MAX_TOTAL_PAYLOAD_BYTES } from './git/safetyFilter';
import { handoffFindingsToAgent } from './handoff/agentRouter';
import { cleanupStalePromptTempFiles } from './handoff/safeTerminal';
import { SessionStore } from './store/sessionStore';
import { streamReviewEvents } from './stream/sseClient';
import type {
  AuthSessionMeta,
  DiffCandidate,
  FeedbackReason,
  IdeFinding,
  PersistedReviewSession,
  RepoDescriptor,
  RepoRuleFile,
  ReviewCheckpoint,
  ReviewPanelState,
  ReviewScope,
} from './types';
import { ScanDrixCodeActionProvider } from './ui/codeActions';
import { InlineCommentManager } from './ui/commentController';
import { DiagnosticManager } from './ui/diagnostics';
import { FindingsTreeProvider, type FindingTreeNode, HistoryTreeProvider } from './ui/findingsTree';
import { REVIEWED_DIFF_SCHEME, ReviewedDiffProvider } from './ui/reviewedDiffProvider';
import { ReviewWebviewProvider, type WebviewAction } from './ui/reviewWebview';
import { ScanDrixStatusBar } from './ui/statusBar';

async function safeReadJsonOrErrorText<T>(res: Response): Promise<{ data: T | null; errorMessage?: string }> {
  const text = await res.text();
  if (!text.trim()) {
    return { data: null };
  }
  try {
    const parsed = JSON.parse(text) as T & { error?: { message?: string } | string };
    const errMsg =
      typeof parsed.error === 'string'
        ? parsed.error
        : parsed.error && typeof parsed.error === 'object'
          ? parsed.error.message
          : undefined;
    return { data: parsed, errorMessage: errMsg };
  } catch {
    const clean = text.replace(/<[^>]+>/g, ' ').replace(/\s+/g, ' ').trim().slice(0, 180);
    return { data: null, errorMessage: clean || `HTTP ${res.status}` };
  }
}

export async function activate(context: vscode.ExtensionContext): Promise<void> {
  const extensionVersion = String((context.extension.packageJSON as { version?: string } | undefined)?.version ?? '0.1.3');
  const outputChannel = vscode.window.createOutputChannel('ScanDrix');
  const uriHandler = new ScanDrixUriHandler();
  const authManager = new AuthManager(context.secrets, uriHandler);
  const sessionStore = new SessionStore(context.workspaceState);
  const gitBridge = new GitBridge();
  const diffProvider = new ReviewedDiffProvider();
  const commentManager = new InlineCommentManager();
  const diagnosticManager = new DiagnosticManager();
  const statusBar = new ScanDrixStatusBar();
  const findingsTree = new FindingsTreeProvider(false);
  const nitpicksTree = new FindingsTreeProvider(true);
  const historyTree = new HistoryTreeProvider();
  const webviewProvider = new ReviewWebviewProvider(context.extensionUri);

  context.subscriptions.push(
    outputChannel,
    vscode.window.registerUriHandler(uriHandler),
    authManager,
    gitBridge,
    commentManager,
    diagnosticManager,
    statusBar,
    vscode.languages.registerCodeActionsProvider(
      { scheme: 'file' },
      new ScanDrixCodeActionProvider(diagnosticManager),
      { providedCodeActionKinds: ScanDrixCodeActionProvider.providedCodeActionKinds },
    ),
    vscode.workspace.registerTextDocumentContentProvider(REVIEWED_DIFF_SCHEME, diffProvider),
    vscode.window.registerWebviewViewProvider('scandrix.reviewPanel', webviewProvider),
    vscode.window.createTreeView('scandrix.findingsView', { treeDataProvider: findingsTree, showCollapseAll: true }),
    vscode.window.createTreeView('scandrix.nitpicksView', { treeDataProvider: nitpicksTree, showCollapseAll: true }),
    vscode.window.createTreeView('scandrix.historyView', { treeDataProvider: historyTree }),
  );

  void cleanupStalePromptTempFiles();
  await gitBridge.initialize();

  let sessionMeta: AuthSessionMeta | null = await authManager.getSessionMeta();
  let repos: RepoDescriptor[] = await gitBridge.describeRepositories();
  let activeRepoRoot = repos[0]?.rootPath ?? '';
  let baseBranch = repos[0]?.defaultBaseBranch ?? '';
  let scope: ReviewScope = 'all';
  let searchQuery = '';
  let candidates: DiffCandidate[] = [];
  let cachedRecentMessages: string[] = [];
  let cachedRuleFiles: RepoRuleFile[] = [];
  let cachedBaseSha = '';
  let cachedHeadSha = '';
  let activeSession: PersistedReviewSession | null = null;
  let activeAbort: AbortController | null = null;
  let progressStage = '';
  let progressMessage = '';
  let progressPercent = 0;
  let statusBanner: ReviewPanelState['statusBanner'] = null;
  let refreshTimer: ReturnType<typeof setTimeout> | null = null;
  let autoReviewGeneration = 0;

  const pushPanelState = (): void => {
    const settings = getExtensionSettings();
    const findings = activeSession?.findings ?? [];
    const panelState: ReviewPanelState = {
      signedIn: sessionMeta !== null,
      isTrusted: settings.isTrusted,
      region: settings.region,
      customApiBaseUrl: settings.customApiBaseUrl,
      session: sessionMeta,
      repos,
      activeRepoRoot,
      baseBranch,
      scope,
      searchQuery,
      candidates: candidates.map((c) => ({
        path: c.path,
        status: c.status,
        selected: c.selected,
        byteSize: c.byteSize,
      })),
      reviewRunning: activeAbort !== null,
      activeReviewId: activeAbort ? (activeSession?.reviewId ?? null) : null,
      activeSessionStatus: activeSession?.status ?? null,
      progressStage,
      progressMessage,
      progressPercent,
      statusBanner,
      agentType: settings.agentType,
      autoStartTask: settings.autoStartTask,
      autoReviewMode: settings.autoReviewMode,
      findingsCount: findings.filter((f) => !f.isNitpick && f.status === 'open').length,
      nitpicksCount: findings.filter((f) => f.isNitpick && f.status === 'open').length,
    };
    webviewProvider.postState(panelState);
    statusBar.update(panelState);
  };

  const authorizedFetch = async (url: string, init: RequestInit): Promise<Response> => {
    let token = await authManager.getValidAccessToken();
    if (!token) {
      throw new Error('Sign in to ScanDrix before continuing.');
    }
    const headers = new Headers(init.headers);
    headers.set('Authorization', `Bearer ${token}`);
    let res = await fetch(url, { ...init, headers });

    if (res.status === 401) {
      token = await authManager.refreshAccessToken();
      if (token) {
        headers.set('Authorization', `Bearer ${token}`);
        res = await fetch(url, { ...init, headers });
      }
    }
    return res;
  };

  const attachReviewStream = async (
    targetSession: PersistedReviewSession,
    apiBaseUrl: string,
    abortCtrl: AbortController,
    onCompleted?: () => Promise<void>,
  ): Promise<void> => {
    await streamReviewEvents(
      apiBaseUrl,
      targetSession.reviewId,
      () => authManager.getValidAccessToken(),
      () => authManager.refreshAccessToken(),
      abortCtrl.signal,
      {
        onProgress: (stage, message, completedFiles, totalFiles) => {
          progressStage = stage;
          progressMessage = message;
          progressPercent = totalFiles > 0 ? Math.round((completedFiles / totalFiles) * 90) + 10 : 35;
          pushPanelState();
        },
        onFinding: (finding) => {
          if (targetSession.findings.some((existing) => existing.id === finding.id)) {
            return;
          }
          targetSession.findings.push(finding);
          if (finding.isNitpick) {
            targetSession.nitpicksCount++;
          } else {
            targetSession.findingsCount++;
          }
          if (finding.beforeText !== undefined || finding.afterText !== undefined) {
            diffProvider.registerSnapshot(finding);
          }
          commentManager.upsertFindingThread(finding, targetSession.repoRoot);
          diagnosticManager.syncFindings(targetSession.findings, targetSession.repoRoot);
          findingsTree.setFindings(targetSession.findings, targetSession.repoRoot);
          nitpicksTree.setFindings(targetSession.findings, targetSession.repoRoot);
          void sessionStore.upsertSession(targetSession);
          pushPanelState();
        },
        onWarning: (msg) => {
          targetSession.warnings.push(msg);
          statusBanner = { kind: 'warning', text: msg };
          void sessionStore.upsertSession(targetSession);
          pushPanelState();
        },
        onComplete: async (summary) => {
          targetSession.status = 'COMPLETED';
          progressPercent = 100;
          progressMessage = `Done (${summary.findings_count} issue(s), ${summary.nitpicks_count} nitpick(s))`;
          await sessionStore.upsertSession(targetSession);
          if (onCompleted) {
            await onCompleted();
          }
          // Refresh hourly quota/plan metadata after completion so sidebar usage badge stays accurate.
          void authManager.syncSessionFromBackend().then((meta) => {
            if (meta) {
              sessionMeta = meta;
              pushPanelState();
            }
          });
          statusBanner = {
            kind: 'success',
            text: `Review complete: ${summary.findings_count} issue(s), ${summary.nitpicks_count} nitpick(s).`,
          };
          historyTree.setSessions(sessionStore.listSessions(targetSession.repoRoot, targetSession.branch));
          notifyReviewComplete(summary.findings_count, summary.nitpicks_count, outputChannel);
        },
        onError: async (err) => {
          targetSession.status = targetSession.findings.length > 0 ? 'PARTIAL' : 'FAILED';
          await sessionStore.upsertSession(targetSession);
          historyTree.setSessions(sessionStore.listSessions(targetSession.repoRoot, targetSession.branch));
          statusBanner = { kind: 'error', text: err.message };
          vscode.window.showErrorMessage(`ScanDrix review error: ${err.message}`);
        },
      },
    );
  };

  const renderSessionIntoViews = (session: PersistedReviewSession | null): void => {
    activeSession = session;
    commentManager.clearAll();
    const root = session?.repoRoot ?? activeRepoRoot;
    const list = session?.findings ?? [];
    findingsTree.setFindings(list, root);
    nitpicksTree.setFindings(list, root);
    diagnosticManager.syncFindings(list, root);
    for (const f of list) {
      if (f.beforeText !== undefined || f.afterText !== undefined) {
        diffProvider.registerSnapshot(f);
      }
      commentManager.upsertFindingThread(f, root);
    }
    const activeRepo = repos.find((r) => r.rootPath === activeRepoRoot);
    historyTree.setSessions(sessionStore.listSessions(activeRepoRoot, activeRepo?.branch));
  };

  const resumeIfInFlight = async (session: PersistedReviewSession | null): Promise<void> => {
    if (!session || session.status !== 'PROCESSING' || activeAbort !== null) {
      return;
    }
    const token = await authManager.getValidAccessToken();
    if (!token) {
      return;
    }
    const settings = getExtensionSettings();
    const abortCtrl = new AbortController();
    activeAbort = abortCtrl;
    progressStage = 'reconnecting';
    progressMessage = 'Reconnecting to active review stream...';
    progressPercent = 25;
    pushPanelState();

    try {
      await attachReviewStream(session, settings.apiBaseUrl, abortCtrl);
    } finally {
      if (activeAbort === abortCtrl) {
        activeAbort = null;
      }
      pushPanelState();
    }
  };

  const refreshGitCandidates = async (preserveSelection = true): Promise<void> => {
    repos = await gitBridge.describeRepositories();
    if (!repos.some((r) => r.rootPath === activeRepoRoot)) {
      activeRepoRoot = repos[0]?.rootPath ?? '';
      baseBranch = repos[0]?.defaultBaseBranch ?? '';
    }
    const repo = gitBridge.getRepositoryByRoot(activeRepoRoot);
    if (!repo) {
      candidates = [];
      pushPanelState();
      return;
    }

    const prevSelection = new Map(candidates.map((c) => [c.path, c.selected]));
    const settings = getExtensionSettings();
    const bundle = await collectDiffBundle(gitBridge, repo, scope, baseBranch, settings.respectGitIgnore);
    candidates = bundle.candidates.map((c) => ({
      ...c,
      selected: preserveSelection && prevSelection.has(c.path) ? Boolean(prevSelection.get(c.path)) : true,
    }));
    cachedRecentMessages = bundle.recentMessages;
    cachedRuleFiles = bundle.ruleFiles;
    cachedBaseSha = bundle.baseSha;
    cachedHeadSha = bundle.headSha;

    const repoDesc = repos.find((r) => r.rootPath === activeRepoRoot);
    if (
      repoDesc &&
      (!activeSession ||
        activeSession.repoRoot !== repoDesc.rootPath ||
        activeSession.branch !== repoDesc.branch)
    ) {
      const latest = sessionStore.getLatestSession(repoDesc.rootPath, repoDesc.branch) ?? null;
      renderSessionIntoViews(latest);
      if (latest?.status === 'PROCESSING') {
        void resumeIfInFlight(latest);
      }
    } else if (repoDesc) {
      historyTree.setSessions(sessionStore.listSessions(repoDesc.rootPath, repoDesc.branch));
    }

    pushPanelState();
  };

  const scheduleCandidatesRefresh = (): void => {
    if (refreshTimer) {
      clearTimeout(refreshTimer);
    }
    refreshTimer = setTimeout(() => {
      void refreshGitCandidates(true);
    }, 300);
  };

  const runReview = async (
    triggerReason: 'manual' | 'auto' | 'prompt' | 'retry' | 'single-file' = 'manual',
    onlyRelPath?: string,
  ): Promise<void> => {
    const token = await authManager.getValidAccessToken();
    if (!token) {
      statusBanner = { kind: 'warning', text: 'Sign in to ScanDrix before running a review.' };
      pushPanelState();
      return;
    }

    const repoDesc = repos.find((r) => r.rootPath === activeRepoRoot) ?? repos[0];
    if (!repoDesc) {
      statusBanner = { kind: 'warning', text: 'No Git repository detected in the current workspace.' };
      pushPanelState();
      return;
    }

    if (activeAbort) {
      await cancelActiveReview();
    }

    await refreshGitCandidates(true);
    const chosen = onlyRelPath
      ? candidates.filter((c) => c.path === onlyRelPath)
      : candidates.filter((c) => c.selected);
    if (chosen.length === 0) {
      statusBanner = {
        kind: 'info',
        text: onlyRelPath
          ? `No uncommitted or branch changes found for ${onlyRelPath}.`
          : 'No changed files selected for review.',
      };
      pushPanelState();
      return;
    }

    const checkpoint: ReviewCheckpoint | undefined = sessionStore.getCheckpoint(
      repoDesc.rootPath,
      repoDesc.branch,
      scope,
      baseBranch,
    );
    let filesToSend = chosen;
    // Bypass incremental checkpoint dedup when explicitly retrying or reviewing a single file.
    if (triggerReason !== 'retry' && triggerReason !== 'single-file') {
      if (checkpoint && checkpoint.baseSha === cachedBaseSha) {
        filesToSend = chosen.filter((c) => checkpoint.fileHashes[c.path] !== c.sha256);
        if (filesToSend.length === 0) {
          statusBanner = { kind: 'info', text: 'No new changes since last review for this scope.' };
          pushPanelState();
          if (triggerReason === 'manual') {
            vscode.window.showInformationMessage('ScanDrix: No new changes since last review.');
          }
          return;
        }
      } else if (checkpoint && checkpoint.baseSha !== cachedBaseSha) {
        await sessionStore.invalidateCheckpointsForBranch(repoDesc.rootPath, repoDesc.branch);
      }
    }

    let totalBytes = 0;
    const boundedFiles: DiffCandidate[] = [];
    const skippedOverBudget: string[] = [];
    for (const f of filesToSend) {
      if (totalBytes + f.byteSize > MAX_TOTAL_PAYLOAD_BYTES) {
        skippedOverBudget.push(f.path);
        continue;
      }
      totalBytes += f.byteSize;
      boundedFiles.push(f);
    }

    if (boundedFiles.length === 0) {
      statusBanner = {
        kind: 'error',
        text: 'Selected diff exceeds the 3.5 MB local upload budget (4 MiB server limit). Deselect large files and retry.',
      };
      pushPanelState();
      return;
    }

    const settings = getExtensionSettings();
    const abortCtrl = new AbortController();
    activeAbort = abortCtrl;
    progressStage = 'submitting';
    progressMessage = `Submitting ${boundedFiles.length} file(s)...`;
    progressPercent = 10;
    statusBanner = skippedOverBudget.length > 0
      ? {
          kind: 'warning',
          text: `Skipped ${skippedOverBudget.length} file(s) due to the 3.5 MB local upload budget (4 MiB server limit).`,
        }
      : null;
    pushPanelState();

    try {
      const res = await authorizedFetch(`${settings.apiBaseUrl}/v1/ide/reviews`, {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          'X-ScanDrix-IDE-Version': extensionVersion,
        },
        signal: abortCtrl.signal,
        body: JSON.stringify({
          repo_remote: repoDesc.remoteUrl || repoDesc.name,
          branch: repoDesc.branch,
          base_ref: baseBranch,
          base_sha: cachedBaseSha,
          head_sha: cachedHeadSha,
          scope,
          commit_context: {
            recent_messages: cachedRecentMessages,
            ticket_refs: extractTicketRefs(cachedRecentMessages),
          },
          rule_files: cachedRuleFiles,
          files: boundedFiles.map((f) => ({
            path: f.path,
            status: f.status,
            sha256: f.sha256,
            diff: f.diff,
            untracked: f.untracked,
            before_snippet: f.beforeSnippet,
            after_snippet: f.afterSnippet,
          })),
        }),
      });

      const parsed = await safeReadJsonOrErrorText<{
        review_id?: string;
        hourly_used?: number;
        hourly_limit?: number;
      }>(res);

      if (!res.ok || !parsed.data?.review_id) {
        throw new Error(parsed.errorMessage || `Failed starting review (${res.status})`);
      }
      const body = parsed.data;

      if (sessionMeta && typeof body.hourly_used === 'number' && typeof body.hourly_limit === 'number') {
        sessionMeta = {
          ...sessionMeta,
          limits: { hourly_ide_limit: body.hourly_limit, hourly_ide_used: body.hourly_used },
        };
      }

      const newSession: PersistedReviewSession = {
        reviewId: body.review_id!,
        repoRoot: repoDesc.rootPath,
        branch: repoDesc.branch,
        scope,
        baseRef: baseBranch,
        status: 'PROCESSING',
        createdAt: new Date().toISOString(),
        findingsCount: 0,
        nitpicksCount: 0,
        warnings: [],
        findings: [],
      };
      renderSessionIntoViews(newSession);
      await sessionStore.upsertSession(newSession);
      pushPanelState();

      await attachReviewStream(newSession, settings.apiBaseUrl, abortCtrl, async () => {
        const hashes: Record<string, string> = {};
        for (const f of chosen) {
          if (boundedFiles.some((b) => b.path === f.path) || checkpoint?.fileHashes[f.path] === f.sha256) {
            hashes[f.path] = f.sha256;
          }
        }
        await sessionStore.saveCheckpoint({
          repoRoot: repoDesc.rootPath,
          branch: repoDesc.branch,
          scope,
          baseRef: baseBranch,
          baseSha: cachedBaseSha,
          fileHashes: hashes,
          updatedAt: new Date().toISOString(),
        });
      });
    } catch (err) {
      if (!abortCtrl.signal.aborted) {
        const msg = err instanceof Error ? err.message : String(err);
        statusBanner = { kind: 'error', text: msg };
        vscode.window.showErrorMessage(`ScanDrix: ${msg}`);
      }
    } finally {
      if (activeAbort === abortCtrl) {
        activeAbort = null;
      }
      pushPanelState();
    }
  };

  const cancelActiveReview = async (): Promise<void> => {
    const abortCtrl = activeAbort;
    const revId = activeSession?.reviewId;
    activeAbort = null;
    abortCtrl?.abort();

    if (activeSession) {
      activeSession.status = 'CANCELLED';
      await sessionStore.upsertSession(activeSession);
      historyTree.setSessions(sessionStore.listSessions(activeRepoRoot));
    }
    statusBanner = { kind: 'info', text: 'Review cancelled.' };
    pushPanelState();

    if (revId) {
      const { apiBaseUrl } = getExtensionSettings();
      try {
        const res = await authorizedFetch(`${apiBaseUrl}/v1/ide/reviews/${encodeURIComponent(revId)}/cancel`, {
          method: 'POST',
        });
        if (!res.ok) {
          outputChannel.appendLine(`[cancel] Failed cancelling review ${revId}: HTTP ${res.status}`);
          statusBanner = {
            kind: 'warning',
            text: `Stopped locally, but server cancel returned HTTP ${res.status}.`,
          };
          pushPanelState();
        }
      } catch (err) {
        const msg = err instanceof Error ? err.message : String(err);
        outputChannel.appendLine(`[cancel] Failed cancelling review ${revId}: ${msg}`);
        statusBanner = {
          kind: 'warning',
          text: 'Stopped locally, but could not notify the ScanDrix server to cancel.',
        };
        pushPanelState();
      }
    }
  };

  const reviewCurrentFile = async (): Promise<void> => {
    const editor = vscode.window.activeTextEditor;
    if (!editor || editor.document.uri.scheme !== 'file') {
      vscode.window.showInformationMessage('Open a repository file to review it with ScanDrix.');
      return;
    }
    const fileFsPath = editor.document.uri.fsPath;
    const matchedRepo = repos.find((r) => {
      const rel = path.relative(r.rootPath, fileFsPath);
      return rel && !rel.startsWith('..') && !path.isAbsolute(rel);
    });
    if (!matchedRepo) {
      vscode.window.showWarningMessage('Active file is not inside a detected Git repository.');
      return;
    }
    activeRepoRoot = matchedRepo.rootPath;
    baseBranch = matchedRepo.defaultBaseBranch;
    const relPosix = path.relative(matchedRepo.rootPath, fileFsPath).split(path.sep).join('/');
    await runReview('single-file', relPosix);
  };

  const resolveFindingArg = (arg?: unknown): { finding: IdeFinding; repoRoot: string } | undefined => {
    if (arg && typeof arg === 'object') {
      if ('thread' in arg || 'comments' in arg) {
        const binding = commentManager.findByThread(arg as vscode.CommentThread);
        if (binding) return { finding: binding.finding, repoRoot: binding.repoRoot };
      }
      if ('kind' in arg && (arg as FindingTreeNode).kind === 'finding') {
        const node = arg as Extract<FindingTreeNode, { kind: 'finding' }>;
        return { finding: node.finding, repoRoot: node.repoRoot };
      }
      if ('id' in arg && 'filePath' in arg) {
        return { finding: arg as IdeFinding, repoRoot: activeSession?.repoRoot ?? activeRepoRoot };
      }
    }
    return undefined;
  };

  const markFindingStatus = async (finding: IdeFinding, status: IdeFinding['status']): Promise<void> => {
    finding.status = status;
    if (activeSession) {
      await sessionStore.updateFindingStatus(activeSession.reviewId, finding.id, status);
    }
    const root = activeSession?.repoRoot ?? activeRepoRoot;
    if (status === 'open') {
      commentManager.upsertFindingThread(finding, root, true);
    } else {
      commentManager.removeFindingThread(finding.id);
    }
    findingsTree.setFindings(activeSession?.findings ?? [], root);
    nitpicksTree.setFindings(activeSession?.findings ?? [], root);
    diagnosticManager.syncFindings(activeSession?.findings ?? [], root);
    pushPanelState();
  };

  context.subscriptions.push(
    webviewProvider.onDidReceiveAction(async (action: WebviewAction) => {
      switch (action.type) {
        case 'ready':
          sessionMeta = (await authManager.syncSessionFromBackend()) ?? sessionMeta;
          await refreshGitCandidates(true);
          break;
        case 'signIn':
          await authManager.signIn();
          break;
        case 'signInManualCode':
          await authManager.signInWithManualCode();
          break;
        case 'signInSelfHosted':
          await authManager.configureSelfHostedAndSignIn();
          break;
        case 'signOut':
          await authManager.signOut();
          break;
        case 'setRegion':
          await vscode.workspace
            .getConfiguration('scandrix')
            .update('accountRegion', action.region, vscode.ConfigurationTarget.Global);
          pushPanelState();
          break;
        case 'selectRepo':
          activeRepoRoot = action.rootPath;
          baseBranch = repos.find((r) => r.rootPath === activeRepoRoot)?.defaultBaseBranch ?? '';
          activeSession = null;
          await refreshGitCandidates(false);
          break;
        case 'switchWorktree':
          await vscode.commands.executeCommand('scandrix.switchWorktree');
          break;
        case 'selectBaseBranch':
          baseBranch = action.branch;
          await refreshGitCandidates(true);
          break;
        case 'setScope':
          scope = action.scope;
          await refreshGitCandidates(true);
          break;
        case 'setSearch':
          searchQuery = action.query;
          pushPanelState();
          break;
        case 'toggleFile':
          candidates = candidates.map((c) =>
            c.path === action.path ? { ...c, selected: action.selected } : c,
          );
          pushPanelState();
          break;
        case 'toggleAllFiles':
          candidates = candidates.map((c) => ({ ...c, selected: action.selected }));
          pushPanelState();
          break;
        case 'startReview':
          await runReview('manual');
          break;
        case 'reviewCurrentFile':
          await reviewCurrentFile();
          break;
        case 'retryReview':
          await runReview('retry');
          break;
        case 'resumeReview':
          if (activeSession?.status === 'PROCESSING') {
            await resumeIfInFlight(activeSession);
          }
          break;
        case 'cancelReview':
          await cancelActiveReview();
          break;
        case 'openSettings':
          await vscode.commands.executeCommand('scandrix.openSettings');
          break;
        case 'refreshFiles':
          await refreshGitCandidates(true);
          break;
      }
    }),
  );

  context.subscriptions.push(
    authManager.onDidChangeAuth((meta) => {
      sessionMeta = meta;
      pushPanelState();
    }),
    vscode.workspace.onDidGrantWorkspaceTrust(() => {
      pushPanelState();
      void maybeOfferCliBootstrap(sessionStore);
    }),
    vscode.workspace.onDidChangeConfiguration((e) => {
      if (e.affectsConfiguration('scandrix')) {
        if (e.affectsConfiguration('scandrix.respectGitIgnore')) {
          void refreshGitCandidates(true);
        } else {
          pushPanelState();
        }
      }
    }),
    gitBridge.onDidChangeRepos(() => {
      scheduleCandidatesRefresh();
    }),
    gitBridge.onDidDetectCommit(async ({ repo, message }) => {
      const settings = getExtensionSettings();
      if (!settings.isTrusted || settings.autoReviewMode === 'disabled') {
        return;
      }
      activeRepoRoot = repo.rootUri.fsPath;
      const myGeneration = ++autoReviewGeneration;

      if (settings.autoReviewMode === 'prompt') {
        const preview = message.length > 56 ? `${message.slice(0, 56)}…` : message;
        const pick = await vscode.window.showInformationMessage(
          `Review commit "${preview}" with ScanDrix?`,
          'Review',
          'Dismiss',
        );
        if (pick === 'Review' && myGeneration === autoReviewGeneration) {
          await runReview('prompt');
        }
        return;
      }

      if (settings.autoReviewMode === 'auto') {
        let cancelled = false;
        await vscode.window.withProgress(
          {
            location: vscode.ProgressLocation.Notification,
            title: `ScanDrix: Auto-reviewing commit "${message.slice(0, 40)}"`,
            cancellable: true,
          },
          async (progress, cancelToken) => {
            cancelToken.onCancellationRequested(() => {
              cancelled = true;
            });
            for (let sec = 10; sec > 0 && !cancelled && myGeneration === autoReviewGeneration; sec--) {
              progress.report({ message: `Starting in ${sec}s...`, increment: 10 });
              await new Promise((r) => setTimeout(r, 1000));
            }
          },
        );
        if (!cancelled && myGeneration === autoReviewGeneration) {
          await runReview('auto');
        }
      }
    }),
  );

  context.subscriptions.push(
    vscode.commands.registerCommand('scandrix.focusView', () =>
      vscode.commands.executeCommand('scandrix.reviewPanel.focus'),
    ),
    vscode.commands.registerCommand('scandrix.openSettings', () =>
      vscode.commands.executeCommand('workbench.action.openSettings', '@ext:scandrix.scandrix-vscode'),
    ),
    vscode.commands.registerCommand('scandrix.signIn', () => authManager.signIn()),
    vscode.commands.registerCommand('scandrix.signInManualCode', () => authManager.signInWithManualCode()),
    vscode.commands.registerCommand('scandrix.signInSelfHosted', () => authManager.configureSelfHostedAndSignIn()),
    vscode.commands.registerCommand('scandrix.signOut', () => authManager.signOut()),
    vscode.commands.registerCommand('scandrix.reviewCurrentFile', () => reviewCurrentFile()),
    vscode.commands.registerCommand('scandrix.retryReview', async (session?: PersistedReviewSession) => {
      if (session) {
        activeRepoRoot = session.repoRoot;
        scope = session.scope;
        baseBranch = session.baseRef;
      }
      await runReview('retry');
    }),
    vscode.commands.registerCommand('scandrix.resumeReview', async (session?: PersistedReviewSession) => {
      const target = session ?? activeSession;
      if (target && target.status === 'PROCESSING') {
        activeRepoRoot = target.repoRoot;
        renderSessionIntoViews(target);
        await resumeIfInFlight(target);
      }
    }),
    vscode.commands.registerCommand('scandrix.switchRepository', async () => {
      if (repos.length === 0) return;
      const pick = await vscode.window.showQuickPick(
        repos.map((r) => ({ label: r.name, description: r.branch, rootPath: r.rootPath })),
        { placeHolder: 'Select repository to review' },
      );
      if (pick) {
        activeRepoRoot = pick.rootPath;
        baseBranch = repos.find((r) => r.rootPath === activeRepoRoot)?.defaultBaseBranch ?? '';
        await refreshGitCandidates(false);
      }
    }),
    vscode.commands.registerCommand('scandrix.switchWorktree', async () => {
      const repoDesc = repos.find((r) => r.rootPath === activeRepoRoot);
      if (!repoDesc || repoDesc.worktrees.length === 0) {
        vscode.window.showInformationMessage('No additional Git worktrees found for this repository.');
        return;
      }
      const pick = await vscode.window.showQuickPick(
        repoDesc.worktrees.map((w) => ({
          label: w.branch,
          description: w.isMain ? 'main worktree' : 'linked worktree',
          detail: w.path,
          wtPath: w.path,
        })),
        { placeHolder: 'Select Git worktree to open or focus' },
      );
      if (pick) {
        if (repos.some((r) => r.rootPath === pick.wtPath)) {
          activeRepoRoot = pick.wtPath;
          await refreshGitCandidates(false);
        } else {
          await vscode.commands.executeCommand('vscode.openFolder', vscode.Uri.file(pick.wtPath), {
            forceNewWindow: false,
          });
        }
      }
    }),
    vscode.commands.registerCommand('scandrix.startReview', () => runReview('manual')),
    vscode.commands.registerCommand('scandrix.cancelReview', () => cancelActiveReview()),
    vscode.commands.registerCommand('scandrix.openInEditor', async (arg?: unknown) => {
      const resolved = resolveFindingArg(arg);
      if (!resolved) return;
      const opened = await commentManager.openInEditor(resolved.finding, resolved.repoRoot);
      if (!opened) {
        await diffProvider.openReviewedDiff(resolved.finding);
      }
    }),
    vscode.commands.registerCommand('scandrix.openReviewedDiff', async (arg?: unknown) => {
      const resolved = resolveFindingArg(arg);
      if (resolved) {
        await diffProvider.openReviewedDiff(resolved.finding);
      }
    }),
    vscode.commands.registerCommand('scandrix.fixWithAI', async (arg?: unknown) => {
      const resolved = resolveFindingArg(arg);
      if (resolved) {
        await handoffFindingsToAgent([resolved.finding]);
      }
    }),
    vscode.commands.registerCommand('scandrix.fixAllIssues', async () => {
      await handoffFindingsToAgent(findingsTree.getOpenFindings());
    }),
    vscode.commands.registerCommand('scandrix.fixAllNitpicks', async () => {
      await handoffFindingsToAgent(nitpicksTree.getOpenFindings());
    }),
    vscode.commands.registerCommand('scandrix.fixAllWithAI', async () => {
      const openIssues = findingsTree.getOpenFindings();
      const openNitpicks = nitpicksTree.getOpenFindings();
      if (openIssues.length === 0 && openNitpicks.length === 0) {
        vscode.window.showInformationMessage('No open findings or nitpicks to fix.');
        return;
      }
      const mode = await vscode.window.showQuickPick(
        [
          { label: `All Issues (${openIssues.length})`, selectionMode: 'issues' as const },
          { label: `All Nitpicks (${openNitpicks.length})`, selectionMode: 'nitpicks' as const },
          { label: `Issues + Nitpicks (${openIssues.length + openNitpicks.length})`, selectionMode: 'both' as const },
          { label: 'Select Specific Findings...', selectionMode: 'custom' as const },
        ],
        { placeHolder: 'Choose what to send to Fix with AI' },
      );
      if (!mode) return;
      if (mode.selectionMode === 'issues') {
        await handoffFindingsToAgent(openIssues);
      } else if (mode.selectionMode === 'nitpicks') {
        await handoffFindingsToAgent(openNitpicks);
      } else if (mode.selectionMode === 'both') {
        await handoffFindingsToAgent([...openIssues, ...openNitpicks]);
      } else {
        const allOpen = [...openIssues, ...openNitpicks];
        const picked = await vscode.window.showQuickPick(
          allOpen.map((f) => ({
            label: `[${f.isNitpick ? 'NITPICK' : f.severity}] ${f.title}`,
            description: `${f.filePath}:${f.startLine}`,
            finding: f,
            picked: !f.isNitpick,
          })),
          { canPickMany: true, placeHolder: 'Select findings to include in Fix with AI' },
        );
        if (picked && picked.length > 0) {
          await handoffFindingsToAgent(picked.map((p) => p.finding));
        }
      }
    }),
    vscode.commands.registerCommand('scandrix.applySuggestion', async (arg?: unknown) => {
      const resolved = resolveFindingArg(arg);
      if (!resolved) return;
      const applied = await commentManager.applySuggestionSafely(resolved.finding, resolved.repoRoot);
      if (applied) {
        await markFindingStatus(resolved.finding, 'applied');
      }
    }),
    vscode.commands.registerCommand('scandrix.ignoreFinding', async (arg?: unknown) => {
      const resolved = resolveFindingArg(arg);
      if (resolved) {
        await markFindingStatus(resolved.finding, 'ignored');
      }
    }),
    vscode.commands.registerCommand('scandrix.unresolveFinding', async (arg?: unknown) => {
      const resolved = resolveFindingArg(arg);
      if (!resolved) return;
      const unchanged = await commentManager.verifyLinesUnchanged(resolved.finding, resolved.repoRoot);
      if (!unchanged) {
        const confirm = await vscode.window.showWarningMessage(
          'The underlying lines have drifted or the file was deleted since this finding was reviewed. Re-open anyway?',
          'Re-open',
          'Cancel',
        );
        if (confirm !== 'Re-open') return;
      }
      await markFindingStatus(resolved.finding, 'open');
    }),
    vscode.commands.registerCommand('scandrix.collapseAllThreads', () => {
      commentManager.collapseAll();
    }),
    vscode.commands.registerCommand('scandrix.expandAllThreads', () => {
      commentManager.expandAll();
    }),
    vscode.commands.registerCommand('scandrix.sendFeedback', async (arg?: unknown) => {
      const resolved = resolveFindingArg(arg);
      if (!resolved) return;

      const reasonPick = await vscode.window.showQuickPick<
        vscode.QuickPickItem & { reason: FeedbackReason }
      >(
        [
          { label: 'Incorrect / False Positive', reason: 'incorrect' },
          { label: 'Wrong Line Numbers', reason: 'wrong_lines' },
          { label: 'Not Helpful', reason: 'not_helpful' },
          { label: 'Other', reason: 'other' },
        ],
        { placeHolder: 'Why are you submitting feedback on this finding?' },
      );
      if (!reasonPick) return;

      const comment = await vscode.window.showInputBox({
        prompt: 'Optional details to improve future reviews',
        placeHolder: 'Explain why (optional)...',
      });
      if (comment === undefined) return;

      const { apiBaseUrl } = getExtensionSettings();
      try {
        const res = await authorizedFetch(
          `${apiBaseUrl}/v1/ide/findings/${encodeURIComponent(resolved.finding.id)}/feedback`,
          {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ reason: reasonPick.reason, comment }),
          },
        );
        if (res.ok) {
          if (reasonPick.reason === 'incorrect') {
            await markFindingStatus(resolved.finding, 'ignored');
          }
          vscode.window.showInformationMessage('Thanks — feedback recorded to improve future ScanDrix reviews.');
        } else {
          const parsed = await safeReadJsonOrErrorText(res);
          vscode.window.showErrorMessage(parsed.errorMessage || `Failed submitting feedback (${res.status}).`);
        }
      } catch (err) {
        vscode.window.showErrorMessage(err instanceof Error ? err.message : 'Failed submitting feedback.');
      }
    }),
    vscode.commands.registerCommand('scandrix.loadHistoryReview', (session?: PersistedReviewSession) => {
      if (session) {
        activeRepoRoot = session.repoRoot;
        renderSessionIntoViews(session);
        if (session.status === 'PROCESSING') {
          void resumeIfInFlight(session);
        }
        pushPanelState();
      }
    }),
  );

  await refreshGitCandidates(false);
  void maybeOfferCliBootstrap(sessionStore);
}

export function deactivate(): void {
  // Disposables cleaned up by ExtensionContext
}

function notifyReviewComplete(
  findingsCount: number,
  nitpicksCount: number,
  outputChannel: vscode.OutputChannel,
): void {
  const settings = getExtensionSettings();
  if (settings.completionNotifications) {
    vscode.window.showInformationMessage(
      `ScanDrix review finished: ${findingsCount} issue(s), ${nitpicksCount} nitpick(s).`,
    );
  }
  if (settings.reviewCompletionSound && !vscode.env.remoteName) {
    playSubtleCompletionSound(outputChannel);
  }
}

function playSubtleCompletionSound(outputChannel: vscode.OutputChannel): void {
  const handleErr = (tool: string) => (err: Error | null) => {
    if (err) {
      outputChannel.appendLine(`[sound] Failed playing completion sound via ${tool}: ${err.message}`);
    }
  };
  if (process.platform === 'darwin') {
    execFile('afplay', ['/System/Library/Sounds/Glass.aiff'], handleErr('afplay'));
  } else if (process.platform === 'win32') {
    execFile(
      'powershell',
      ['-NoProfile', '-Command', '[System.Media.SystemSounds]::Asterisk.Play()'],
      handleErr('powershell'),
    );
  } else {
    execFile('paplay', ['/usr/share/sounds/freedesktop/stereo/complete.oga'], handleErr('paplay'));
  }
}

async function maybeOfferCliBootstrap(sessionStore: SessionStore): Promise<void> {
  if (!vscode.workspace.isTrusted || vscode.env.remoteName || sessionStore.wasCliBootstrapPrompted()) {
    return;
  }
  await sessionStore.markCliBootstrapPrompted();
  const choice = await vscode.window.showInformationMessage(
    'Initialize ScanDrix local rules & skills configuration in this workspace?',
    'Initialize .scandrix',
    'Not Now',
  );
  if (choice === 'Initialize .scandrix') {
    const folders = vscode.workspace.workspaceFolders;
    const root = folders?.[0]?.uri;
    if (!root) return;
    const rulesUri = vscode.Uri.joinPath(root, '.scandrix', 'rules.yaml');
    try {
      await vscode.workspace.fs.stat(rulesUri);
      await vscode.window.showTextDocument(rulesUri);
    } catch {
      const template = Buffer.from(
        '# ScanDrix repository review rules\nversion: 1\nrules: []\n',
        'utf8',
      );
      await vscode.workspace.fs.createDirectory(vscode.Uri.joinPath(root, '.scandrix'));
      await vscode.workspace.fs.writeFile(rulesUri, template);
      await vscode.window.showTextDocument(rulesUri);
    }
  }
}
