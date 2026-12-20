import * as crypto from 'node:crypto';
import * as fs from 'node:fs/promises';
import * as os from 'node:os';
import * as path from 'node:path';

export interface LockOptions {
  lockDir?: string;
  staleMs?: number;
  waitTimeoutMs?: number;
  pollMs?: number;
}

const DEFAULT_STALE_MS = 15_000;
const DEFAULT_WAIT_TIMEOUT_MS = 12_000;
const DEFAULT_POLL_MS = 60;

export function getRefreshLockPath(lockKey: string, lockDir = os.tmpdir()): string {
  const digest = crypto.createHash('sha256').update(lockKey).digest('hex').slice(0, 16);
  return path.join(lockDir, `scandrix-auth-refresh-${digest}.lock`);
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function isStaleLock(lockPath: string, staleMs: number): Promise<boolean> {
  try {
    const stat = await fs.stat(lockPath);
    if (Date.now() - stat.mtimeMs > staleMs) {
      return true;
    }
    const raw = await fs.readFile(lockPath, 'utf8');
    const parsed = JSON.parse(raw) as { ts?: unknown };
    return typeof parsed.ts === 'number' && Date.now() - parsed.ts > staleMs;
  } catch {
    return false;
  }
}

/**
 * Serializes token refreshes across multiple VS Code / Cursor / Windsurf / Antigravity
 * windows sharing the same OS SecretStorage so single-use refresh tokens are never
 * rotated concurrently by two windows.
 */
export async function withCrossWindowRefreshLock<T>(
  lockKey: string,
  fn: () => Promise<T>,
  options: LockOptions = {},
): Promise<T> {
  const staleMs = options.staleMs ?? DEFAULT_STALE_MS;
  const waitTimeoutMs = options.waitTimeoutMs ?? DEFAULT_WAIT_TIMEOUT_MS;
  const pollMs = options.pollMs ?? DEFAULT_POLL_MS;
  const lockPath = getRefreshLockPath(lockKey, options.lockDir);
  const deadline = Date.now() + waitTimeoutMs;
  const ownerToken = `${process.pid}-${crypto.randomBytes(6).toString('hex')}`;
  let acquired = false;

  while (Date.now() < deadline) {
    try {
      const handle = await fs.open(lockPath, 'wx', 0o600);
      try {
        await handle.writeFile(
          JSON.stringify({ pid: process.pid, ts: Date.now(), owner: ownerToken }),
          'utf8',
        );
      } finally {
        await handle.close();
      }
      acquired = true;
      break;
    } catch (err) {
      const code = (err as NodeJS.ErrnoException)?.code;
      if (code === 'EEXIST') {
        if (await isStaleLock(lockPath, staleMs)) {
          await fs.unlink(lockPath).catch(() => undefined);
          continue;
        }
        const jitter = Math.floor(Math.random() * 25);
        await sleep(pollMs + jitter);
        continue;
      }
      // If tmpdir cannot be written at all, fall back to running fn() directly;
      // callers still re-check SecretStorage before clearing local credentials.
      break;
    }
  }

  try {
    return await fn();
  } finally {
    if (acquired) {
      try {
        const raw = await fs.readFile(lockPath, 'utf8');
        const parsed = JSON.parse(raw) as { owner?: unknown };
        if (parsed.owner === ownerToken) {
          await fs.unlink(lockPath);
        }
      } catch {
        // Lock was already cleaned up or replaced
      }
    }
  }
}

export interface SecretRefreshStore {
  getAccessToken(): Promise<string | undefined>;
  getRefreshToken(): Promise<string | undefined>;
  getExpiresAt(): Promise<number>;
  persist(payload: { access_token: string; refresh_token: string; expires_in?: number }): Promise<void>;
  clearLocal(): Promise<void>;
}

export interface CoordinatedRefreshOptions extends LockOptions {
  apiBaseUrl: string;
  fetchImpl?: typeof fetch;
  minValidMs?: number;
}

/**
 * Coordinates single-use refresh token rotation across windows:
 * 1. Acquires the cross-window lock.
 * 2. Re-reads SecretStorage so a window waiting behind another reuses the newly issued token.
 * 3. On 401/403, re-reads SecretStorage before clearing local state in case another window
 *    rotated the token without the lock (e.g. unwritable tmpdir), and never posts /logout
 *    with an already-rejected refresh token.
 */
export async function executeCoordinatedRefresh(
  store: SecretRefreshStore,
  options: CoordinatedRefreshOptions,
): Promise<string | null> {
  const fetchFn = options.fetchImpl ?? fetch;
  const minValidMs = options.minValidMs ?? 120_000;

  return withCrossWindowRefreshLock(
    options.apiBaseUrl,
    async () => {
      const [latestAccess, latestExpiresAt, refreshToken] = await Promise.all([
        store.getAccessToken(),
        store.getExpiresAt(),
        store.getRefreshToken(),
      ]);

      if (latestAccess && latestExpiresAt > Date.now() + minValidMs) {
        return latestAccess;
      }
      if (!refreshToken) {
        return null;
      }

      try {
        const res = await fetchFn(`${options.apiBaseUrl}/v1/auth/ide/refresh`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ refresh_token: refreshToken }),
        });

        if (res.status === 429 || res.status >= 500) {
          return (await store.getAccessToken()) ?? null;
        }

        if (!res.ok) {
          const [newestRefresh, newestAccess] = await Promise.all([
            store.getRefreshToken(),
            store.getAccessToken(),
          ]);
          if (newestRefresh && newestRefresh !== refreshToken && newestAccess) {
            return newestAccess;
          }
          await store.clearLocal();
          return null;
        }

        const payload = (await res.json()) as {
          access_token: string;
          refresh_token: string;
          expires_in?: number;
        };
        await store.persist(payload);
        return payload.access_token;
      } catch {
        return (await store.getAccessToken()) ?? null;
      }
    },
    options,
  );
}
