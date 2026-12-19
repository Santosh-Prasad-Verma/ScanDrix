import { execFile } from 'node:child_process';
import * as path from 'node:path';
import { promisify } from 'node:util';
import * as vscode from 'vscode';
import type { RepoDescriptor } from '../types';

const execFileAsync = promisify(execFile);

export interface GitChange {
  uri: vscode.Uri;
  originalUri: vscode.Uri;
  renameUri?: vscode.Uri;
  status: number;
}

export interface GitRepository {
  rootUri: vscode.Uri;
  state: {
    HEAD?: { name?: string; commit?: string; ahead?: number; behind?: number };
    refs: Array<{ name?: string; commit?: string; type: number }>;
    remotes: Array<{ name: string; fetchUrl?: string; pushUrl?: string }>;
    workingTreeChanges: GitChange[];
    indexChanges: GitChange[];
    untrackedChanges?: GitChange[];
    onDidChange: vscode.Event<void>;
  };
  diffWithHEAD(path?: string): Promise<string>;
  diffIndexWithHEAD(path?: string): Promise<string>;
  diffBetween(ref1: string, ref2: string, path?: string): Promise<string>;
}

interface GitExtensionAPI {
  repositories: GitRepository[];
  onDidOpenRepository: vscode.Event<GitRepository>;
  onDidCloseRepository: vscode.Event<GitRepository>;
}

export class GitBridge implements vscode.Disposable {
  private api: GitExtensionAPI | null = null;
  private disposables: vscode.Disposable[] = [];
  private repoListeners = new Map<string, vscode.Disposable>();
  private lastHeadByRepo = new Map<string, string>();

  private readonly onReposChangedEmitter = new vscode.EventEmitter<void>();
  private readonly onNewCommitEmitter = new vscode.EventEmitter<{ repo: GitRepository; commitSha: string; message: string }>();

  readonly onDidChangeRepos = this.onReposChangedEmitter.event;
  readonly onDidDetectCommit = this.onNewCommitEmitter.event;

  async initialize(): Promise<void> {
    const gitExt = vscode.extensions.getExtension<{ getAPI(version: number): GitExtensionAPI }>('vscode.git');
    if (!gitExt) {
      return;
    }
    const exports = gitExt.isActive ? gitExt.exports : await gitExt.activate();
    this.api = exports.getAPI(1);

    for (const repo of this.api.repositories) {
      this.watchRepo(repo);
    }
    this.disposables.push(
      this.onReposChangedEmitter,
      this.onNewCommitEmitter,
      this.api.onDidOpenRepository((repo) => {
        this.watchRepo(repo);
        this.onReposChangedEmitter.fire();
      }),
      this.api.onDidCloseRepository((repo) => {
        const key = repo.rootUri.fsPath;
        this.repoListeners.get(key)?.dispose();
        this.repoListeners.delete(key);
        this.lastHeadByRepo.delete(key);
        this.onReposChangedEmitter.fire();
      }),
    );
  }

  dispose(): void {
    for (const d of this.repoListeners.values()) {
      d.dispose();
    }
    this.repoListeners.clear();
    for (const d of this.disposables) {
      d.dispose();
    }
    this.disposables = [];
  }

  getRepositories(): GitRepository[] {
    return this.api?.repositories ?? [];
  }

  getRepositoryByRoot(rootPath: string): GitRepository | undefined {
    return this.getRepositories().find((r) => r.rootUri.fsPath === rootPath) ?? this.getRepositories()[0];
  }

  async describeRepositories(): Promise<RepoDescriptor[]> {
    const repos = this.getRepositories();
    const out: RepoDescriptor[] = [];

    for (const repo of repos) {
      const rootPath = repo.rootUri.fsPath;
      const head = repo.state.HEAD;
      const isDetached = !head?.name;
      const branch = head?.name || (head?.commit ? head.commit.slice(0, 8) : 'HEAD');
      const remoteUrl = repo.state.remotes[0]?.fetchUrl || repo.state.remotes[0]?.pushUrl || '';

      const branchSet = new Set<string>();
      for (const ref of repo.state.refs) {
        if (ref.name && !ref.name.endsWith('/HEAD')) {
          branchSet.add(ref.name);
        }
      }
      const branches = Array.from(branchSet).sort();
      const defaultBaseBranch = pickDefaultBaseBranch(branches, branch);
      const worktrees = vscode.workspace.isTrusted ? await this.listWorktrees(rootPath) : [];
      const isWorktree = worktrees.some((w) => w.path === rootPath && !w.isMain);

      out.push({
        rootPath,
        name: path.basename(rootPath),
        remoteUrl,
        branch,
        headSha: head?.commit ?? '',
        isDetached,
        isWorktree,
        worktrees,
        branches,
        defaultBaseBranch,
      });
    }

    return out;
  }

  async runGit(rootPath: string, args: string[]): Promise<string> {
    if (!vscode.workspace.isTrusted) {
      return '';
    }
    try {
      const { stdout } = await execFileAsync('git', args, {
        cwd: rootPath,
        maxBuffer: 8 * 1024 * 1024,
      });
      return stdout;
    } catch {
      return '';
    }
  }

  async resolveMergeBase(rootPath: string, baseRef: string): Promise<string> {
    if (!baseRef) {
      return '';
    }
    const out = await this.runGit(rootPath, ['merge-base', baseRef, 'HEAD']);
    return out.trim();
  }

  async getRecentCommitMessages(rootPath: string, baseRef: string, limit = 5): Promise<string[]> {
    const range = baseRef ? `${baseRef}..HEAD` : `HEAD~${limit}..HEAD`;
    const out = await this.runGit(rootPath, ['log', `--max-count=${limit}`, '--pretty=format:%s', range]);
    return out
      .split(/\r?\n/)
      .map((s) => s.trim())
      .filter(Boolean);
  }

  private watchRepo(repo: GitRepository): void {
    const key = repo.rootUri.fsPath;
    if (this.repoListeners.has(key)) {
      return;
    }
    if (repo.state.HEAD?.commit) {
      this.lastHeadByRepo.set(key, repo.state.HEAD.commit);
    }

    const sub = repo.state.onDidChange(() => {
      const nextCommit = repo.state.HEAD?.commit ?? '';
      const prevCommit = this.lastHeadByRepo.get(key) ?? '';
      if (nextCommit && prevCommit && nextCommit !== prevCommit) {
        this.lastHeadByRepo.set(key, nextCommit);
        void this.emitCommitIfNew(repo, nextCommit);
      } else if (nextCommit && !prevCommit) {
        this.lastHeadByRepo.set(key, nextCommit);
      }
      this.onReposChangedEmitter.fire();
    });
    this.repoListeners.set(key, sub);
  }

  private async emitCommitIfNew(repo: GitRepository, commitSha: string): Promise<void> {
    if (!vscode.workspace.isTrusted) {
      return;
    }
    const msg = (await this.runGit(repo.rootUri.fsPath, ['log', '-1', '--pretty=%s', commitSha])).trim();
    this.onNewCommitEmitter.fire({ repo, commitSha, message: msg || commitSha.slice(0, 8) });
  }

  private async listWorktrees(rootPath: string): Promise<Array<{ path: string; branch: string; isMain: boolean }>> {
    const raw = await this.runGit(rootPath, ['worktree', 'list', '--porcelain']);
    if (!raw.trim()) {
      return [];
    }
    const blocks = raw.trim().split(/\n\s*\n/);
    const worktrees: Array<{ path: string; branch: string; isMain: boolean }> = [];
    blocks.forEach((block, idx) => {
      let wtPath = '';
      let branch = '';
      for (const line of block.split(/\r?\n/)) {
        if (line.startsWith('worktree ')) {
          wtPath = line.slice('worktree '.length).trim();
        } else if (line.startsWith('branch ')) {
          branch = line.slice('branch '.length).replace(/^refs\/heads\//, '').trim();
        }
      }
      if (wtPath) {
        worktrees.push({ path: wtPath, branch: branch || 'detached', isMain: idx === 0 });
      }
    });
    return worktrees;
  }
}

function pickDefaultBaseBranch(branches: string[], currentBranch: string): string {
  const preferred = ['origin/main', 'origin/master', 'main', 'master', 'origin/develop', 'develop'];
  for (const candidate of preferred) {
    if (branches.includes(candidate) && candidate !== currentBranch) {
      return candidate;
    }
  }
  return branches.find((b) => b !== currentBranch) ?? '';
}
