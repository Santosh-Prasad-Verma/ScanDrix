export type ReviewScope = 'all' | 'committed' | 'uncommitted';

export type AccountRegion = 'us' | 'eu';

export type AutoReviewMode = 'prompt' | 'auto' | 'disabled';

export type AgentType =
  | 'native'
  | 'claude-code'
  | 'codex-cli'
  | 'opencode'
  | 'cline'
  | 'roo'
  | 'kilo-code'
  | 'augment-code'
  | 'clipboard';

export type FindingSeverity = 'CRITICAL' | 'HIGH' | 'MEDIUM' | 'LOW' | 'INFO';

export type LocalFindingStatus = 'open' | 'ignored' | 'applied';

export type FeedbackReason = 'incorrect' | 'wrong_lines' | 'not_helpful' | 'other';

export interface DiffCandidate {
  path: string;
  status: 'M' | 'A' | 'D' | 'U' | 'R';
  sha256: string;
  diff: string;
  untracked: boolean;
  selected: boolean;
  byteSize: number;
  beforeSnippet?: string;
  afterSnippet?: string;
}

export interface RepoRuleFile {
  path: string;
  content: string;
}

export interface IdeFinding {
  id: string;
  reviewId: string;
  filePath: string;
  startLine: number;
  endLine: number;
  severity: FindingSeverity;
  category: string;
  isNitpick: boolean;
  title: string;
  bodyMarkdown: string;
  fixPrompt: string;
  suggestion?: {
    beforeHash: string;
    replacement: string;
  };
  beforeText?: string;
  afterText?: string;
  status: LocalFindingStatus;
}

export interface PersistedReviewSession {
  reviewId: string;
  repoRoot: string;
  branch: string;
  scope: ReviewScope;
  baseRef: string;
  status: 'QUEUED' | 'PROCESSING' | 'COMPLETED' | 'FAILED' | 'CANCELLED' | 'PARTIAL';
  createdAt: string;
  findingsCount: number;
  nitpicksCount: number;
  warnings: string[];
  findings: IdeFinding[];
}

export interface ReviewCheckpoint {
  repoRoot: string;
  branch: string;
  scope: ReviewScope;
  baseRef: string;
  baseSha: string;
  fileHashes: Record<string, string>;
  updatedAt: string;
}

export interface AuthSessionMeta {
  user: {
    id: string;
    email: string;
  };
  workspace: {
    id: string;
    name: string;
    role: string;
    plan: string | null;
  };
  limits: {
    hourly_ide_limit: number;
    hourly_ide_used: number | null;
  };
}

export interface RepoDescriptor {
  rootPath: string;
  name: string;
  remoteUrl: string;
  branch: string;
  headSha: string;
  isDetached: boolean;
  isWorktree: boolean;
  worktrees: Array<{ path: string; branch: string; isMain: boolean }>;
  branches: string[];
  defaultBaseBranch: string;
}

export interface ReviewPanelState {
  signedIn: boolean;
  isTrusted: boolean;
  region: AccountRegion;
  customApiBaseUrl: string;
  session: AuthSessionMeta | null;
  repos: RepoDescriptor[];
  activeRepoRoot: string;
  baseBranch: string;
  scope: ReviewScope;
  searchQuery: string;
  candidates: Array<{
    path: string;
    status: DiffCandidate['status'];
    selected: boolean;
    byteSize: number;
  }>;
  reviewRunning: boolean;
  activeReviewId: string | null;
  activeSessionStatus: PersistedReviewSession['status'] | null;
  progressStage: string;
  progressMessage: string;
  progressPercent: number;
  statusBanner: { kind: 'info' | 'warning' | 'error' | 'success'; text: string } | null;
  agentType: AgentType;
  autoStartTask: boolean;
  autoReviewMode: AutoReviewMode;
  findingsCount: number;
  nitpicksCount: number;
}
