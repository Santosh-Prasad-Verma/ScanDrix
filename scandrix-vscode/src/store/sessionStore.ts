import * as vscode from 'vscode';
import type { LocalFindingStatus, PersistedReviewSession, ReviewCheckpoint, ReviewScope } from '../types';

const KEY_CHECKPOINTS = 'scandrix.checkpoints.v1';
const KEY_SESSIONS = 'scandrix.sessions.v1';
const KEY_CLI_PROMPTED = 'scandrix.cliBootstrapPrompted.v1';
const MAX_SESSIONS_PER_REPO = 20;
const MAX_SNAPSHOT_SESSIONS_PER_REPO = 3;
const MAX_SNAPSHOT_FIELD_CHARS = 64 * 1024;

function trimSessionSnapshots(sessions: PersistedReviewSession[]): PersistedReviewSession[] {
  const perRepoIdx = new Map<string, number>();
  return sessions.map((s) => {
    const idx = perRepoIdx.get(s.repoRoot) ?? 0;
    perRepoIdx.set(s.repoRoot, idx + 1);
    const keepSnapshots = idx < MAX_SNAPSHOT_SESSIONS_PER_REPO;
    return {
      ...s,
      findings: s.findings.map((f) => {
        if (!keepSnapshots) {
          const { beforeText: _b, afterText: _a, ...rest } = f;
          return rest;
        }
        return {
          ...f,
          beforeText: f.beforeText && f.beforeText.length <= MAX_SNAPSHOT_FIELD_CHARS ? f.beforeText : undefined,
          afterText: f.afterText && f.afterText.length <= MAX_SNAPSHOT_FIELD_CHARS ? f.afterText : undefined,
        };
      }),
    };
  });
}

export class SessionStore {
  constructor(private readonly workspaceState: vscode.Memento) {}

  getCheckpoint(repoRoot: string, branch: string, scope: ReviewScope, baseRef: string): ReviewCheckpoint | undefined {
    const all = this.workspaceState.get<Record<string, ReviewCheckpoint>>(KEY_CHECKPOINTS, {});
    return all[checkpointKey(repoRoot, branch, scope, baseRef)];
  }

  async saveCheckpoint(cp: ReviewCheckpoint): Promise<void> {
    const all = { ...this.workspaceState.get<Record<string, ReviewCheckpoint>>(KEY_CHECKPOINTS, {}) };
    all[checkpointKey(cp.repoRoot, cp.branch, cp.scope, cp.baseRef)] = cp;
    await this.workspaceState.update(KEY_CHECKPOINTS, all);
  }

  async invalidateCheckpointsForBranch(repoRoot: string, branch: string): Promise<void> {
    const all = { ...this.workspaceState.get<Record<string, ReviewCheckpoint>>(KEY_CHECKPOINTS, {}) };
    for (const key of Object.keys(all)) {
      const cp = all[key];
      if (cp && cp.repoRoot === repoRoot && cp.branch === branch) {
        delete all[key];
      }
    }
    await this.workspaceState.update(KEY_CHECKPOINTS, all);
  }

  listSessions(repoRoot?: string, branch?: string): PersistedReviewSession[] {
    const all = this.workspaceState.get<PersistedReviewSession[]>(KEY_SESSIONS, []);
    return all.filter((s) => {
      if (repoRoot && s.repoRoot !== repoRoot) return false;
      if (branch && s.branch !== branch) return false;
      return true;
    });
  }

  getLatestSession(repoRoot: string, branch: string): PersistedReviewSession | undefined {
    return this.listSessions(repoRoot, branch)[0];
  }

  async upsertSession(session: PersistedReviewSession): Promise<void> {
    const existing = this.workspaceState.get<PersistedReviewSession[]>(KEY_SESSIONS, []);
    const filtered = existing.filter((s) => s.reviewId !== session.reviewId);
    const updated = [session, ...filtered];

    // Enforce bounded per-repo history cap so Memento never bloats startup
    const perRepoCounts = new Map<string, number>();
    const bounded = updated.filter((s) => {
      const count = perRepoCounts.get(s.repoRoot) ?? 0;
      if (count >= MAX_SESSIONS_PER_REPO) {
        return false;
      }
      perRepoCounts.set(s.repoRoot, count + 1);
      return true;
    });

    await this.workspaceState.update(KEY_SESSIONS, trimSessionSnapshots(bounded));
  }

  async updateFindingStatus(reviewId: string, findingId: string, status: LocalFindingStatus): Promise<void> {
    const sessions = this.workspaceState.get<PersistedReviewSession[]>(KEY_SESSIONS, []);
    let changed = false;
    const next = sessions.map((s) => {
      if (s.reviewId !== reviewId) return s;
      return {
        ...s,
        findings: s.findings.map((f) => {
          if (f.id !== findingId) return f;
          changed = true;
          return { ...f, status };
        }),
      };
    });
    if (changed) {
      await this.workspaceState.update(KEY_SESSIONS, next);
    }
  }

  wasCliBootstrapPrompted(): boolean {
    return this.workspaceState.get<boolean>(KEY_CLI_PROMPTED, false);
  }

  async markCliBootstrapPrompted(): Promise<void> {
    await this.workspaceState.update(KEY_CLI_PROMPTED, true);
  }
}

function checkpointKey(repoRoot: string, branch: string, scope: ReviewScope, baseRef: string): string {
  return `${repoRoot}::${branch}::${scope}::${baseRef}`;
}
