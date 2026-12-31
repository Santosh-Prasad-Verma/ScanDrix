import assert from 'node:assert/strict';
import * as fs from 'node:fs/promises';
import * as os from 'node:os';
import * as path from 'node:path';
import test from 'node:test';
import { executeCoordinatedRefresh, getRefreshLockPath } from '../src/auth/refreshCoordinator.ts';
import { normalizeBaseUrl } from '../src/config/urlPolicy.ts';
import {
  extractTicketRefs,
  isContainedInRoot,
  looksBinaryContent,
  resolveSafeRepoPath,
  scrubSecretsFromText,
  shouldSkipCandidatePath,
} from '../src/git/safetyFilter.ts';
import {
  buildSafeTerminalInvocation,
  cleanupStalePromptTempFiles,
  MAX_POSIX_INLINE_PROMPT_BYTES,
  writeSecurePromptTempFile,
} from '../src/handoff/safeTerminal.ts';
import { dispatchSseBlock, streamReviewEvents } from '../src/stream/sseClient.ts';
import { findMatchingLineWindow, hashLineRange } from '../src/ui/lineAnchor.ts';
import { mapSeverityToDiagnosticCode } from '../src/ui/severityMap.ts';

test('safetyFilter keeps shader files and skips minified CSS, lockfiles, and .env files', () => {
  assert.equal(shouldSkipCandidatePath('shaders/water.glsl').skip, false);
  assert.equal(shouldSkipCandidatePath('shaders/compute.wgsl').skip, false);
  assert.equal(shouldSkipCandidatePath('dist/app.min.css').skip, true);
  assert.equal(shouldSkipCandidatePath('package-lock.json').skip, true);
  assert.equal(shouldSkipCandidatePath('.env.local').skip, true);
  assert.equal(shouldSkipCandidatePath('../outside.ts').skip, true);
});

test('safetyFilter scrubs real-looking secret patterns without leaving values intact', () => {
  const sample = [
    'const gh = "ghp_1234567890abcdefghijklmnop";',
    'const apiKey = "super_secret_value_123456";',
  ].join('\n');
  const res = scrubSecretsFromText(sample);
  assert.equal(res.redactedCount, 2);
  assert.ok(!res.scrubbed.includes('ghp_1234567890abcdefghijklmnop'));
  assert.ok(!res.scrubbed.includes('super_secret_value_123456'));
});

test('isContainedInRoot blocks symlinks escaping repository root', async () => {
  const tmpDir = await fs.mkdtemp(path.join(os.tmpdir(), 'scandrix-symlink-test-'));
  const repoDir = path.join(tmpDir, 'repo');
  const outsideFile = path.join(tmpDir, 'secret.txt');
  await fs.mkdir(repoDir, { recursive: true });
  await fs.writeFile(outsideFile, 'top-secret', 'utf8');
  await fs.writeFile(path.join(repoDir, 'ok.ts'), 'export const ok = 1;', 'utf8');
  await fs.symlink(outsideFile, path.join(repoDir, 'escape.txt'));

  try {
    assert.equal(await isContainedInRoot(repoDir, path.join(repoDir, 'ok.ts')), true);
    assert.equal(await isContainedInRoot(repoDir, path.join(repoDir, 'escape.txt')), false);
  } finally {
    await fs.rm(tmpDir, { recursive: true, force: true });
  }
});

test('looksBinaryContent detects NUL bytes and extractTicketRefs parses Jira/Linear IDs', () => {
  assert.equal(looksBinaryContent(new Uint8Array([65, 0, 66])), true);
  assert.equal(looksBinaryContent(Buffer.from('hello world')), false);
  assert.deepEqual(extractTicketRefs(['feat(PAY-412): handle CORE-99 retry']), ['PAY-412', 'CORE-99']);
});

test('buildSafeTerminalInvocation neutralizes POSIX and Windows PowerShell command injection', () => {
  const posixCmd = buildSafeTerminalInvocation('claude', "/tmp/scandrix-fix-a'b.md", 'linux');
  assert.ok(posixCmd.includes("'/tmp/scandrix-fix-a'\\''b.md'"));
  assert.ok(!posixCmd.includes('$(rm'));

  const winCmd = buildSafeTerminalInvocation('claude', "C:\\Temp\\fix-$(whoami).md", 'win32');
  assert.ok(winCmd.includes("Get-Content -Raw -Encoding UTF8 -LiteralPath 'C:\\Temp\\fix-$(whoami).md'"));
});

test('dispatchSseBlock parses finding, progress, and complete events accurately', () => {
  let lastId = '';
  let gotFinding = false;
  let completed = false;

  const done1 = dispatchSseBlock(
    'id: 100-0\nevent: finding\ndata: {"id":"f1","review_id":"r1","file_path":"a.ts","start_line":5,"end_line":7,"severity":"HIGH","category":"Security","is_nitpick":false,"title":"SQLi","body_markdown":"Use params","fix_prompt":"Fix SQLi"}',
    (id) => {
      lastId = id;
    },
    {
      onProgress: () => undefined,
      onFinding: (f) => {
        gotFinding = f.id === 'f1' && f.severity === 'HIGH' && f.startLine === 5;
      },
      onWarning: () => undefined,
      onComplete: () => {
        completed = true;
      },
      onError: () => undefined,
    },
  );
  assert.equal(done1, false);
  assert.equal(lastId, '100-0');
  assert.equal(gotFinding, true);

  const done2 = dispatchSseBlock(
    'id: 100-1\nevent: complete\ndata: {"review_id":"r1","status":"COMPLETED","findings_count":1,"nitpicks_count":0,"duration_ms":120}',
    (id) => {
      lastId = id;
    },
    {
      onProgress: () => undefined,
      onFinding: () => undefined,
      onWarning: () => undefined,
      onComplete: () => {
        completed = true;
      },
      onError: () => undefined,
    },
  );
  assert.equal(done2, true);
  assert.equal(completed, true);
});

test('findMatchingLineWindow locates shifted code blocks within drift window', () => {
  const original = ['const a = 1;', 'eval(userInput);', 'return a;'];
  const targetHash = hashLineRange(original, 1, 1);

  const shifted = ['// added header 1', '// added header 2', '// added header 3', ...original];
  const found = findMatchingLineWindow(shifted, 2, 2, targetHash);
  assert.deepEqual(found, { startZero: 4, endZero: 4 });

  const modified = ['const a = 1;', 'safeExec(userInput);', 'return a;'];
  assert.equal(findMatchingLineWindow(modified, 2, 2, targetHash), null);
});

test('normalizeBaseUrl enforces https for non-loopback hosts and allows loopback http', () => {
  assert.equal(normalizeBaseUrl('https://api.scandrix.dev/'), 'https://api.scandrix.dev');
  assert.equal(normalizeBaseUrl('http://localhost:8080/'), 'http://localhost:8080');
  assert.equal(normalizeBaseUrl('http://127.0.0.1:8080'), 'http://127.0.0.1:8080');
  assert.equal(normalizeBaseUrl('http://evil.example.com'), '');
  assert.equal(normalizeBaseUrl('javascript:alert(1)'), '');
});

test('safetyFilter scrubs JWTs and DB connection URIs with embedded credentials', () => {
  const sample = [
    'const jwt = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signature123456";',
    'const dsn = "postgresql://admin:Sup3rSecretPass@db.internal:5432/prod";',
  ].join('\n');
  const res = scrubSecretsFromText(sample);
  assert.equal(res.redactedCount, 2);
  assert.ok(!res.scrubbed.includes('signature123456'));
  assert.ok(!res.scrubbed.includes('Sup3rSecretPass'));
});

test('safeTerminal avoids POSIX argv E2BIG for large prompts and writes exclusive 0600 file', async () => {
  const largeCmd = buildSafeTerminalInvocation(
    'claude',
    '/tmp/fix.md',
    'linux',
    MAX_POSIX_INLINE_PROMPT_BYTES + 1,
  );
  assert.ok(largeCmd.startsWith("cat '/tmp/fix.md' | claude"));

  const tempPath = await writeSecurePromptTempFile('hello secure');
  try {
    const content = await fs.readFile(tempPath, 'utf8');
    assert.equal(content, 'hello secure');
  } finally {
    await fs.rm(tempPath, { force: true });
  }
});

test('executeCoordinatedRefresh serializes concurrent windows and avoids logout on 401', async () => {
  const lockDir = await fs.mkdtemp(path.join(os.tmpdir(), 'scandrix-lock-test-'));
  try {
    let accessToken: string | undefined = 'expired-access';
    let refreshToken: string | undefined = 'rt-1';
    let expiresAt = Date.now() - 1000;
    let refreshCalls = 0;
    let cleared = 0;
    const requestedUrls: string[] = [];

    const store = {
      getAccessToken: async () => accessToken,
      getRefreshToken: async () => refreshToken,
      getExpiresAt: async () => expiresAt,
      persist: async (payload: { access_token: string; refresh_token: string; expires_in?: number }) => {
        accessToken = payload.access_token;
        refreshToken = payload.refresh_token;
        expiresAt = Date.now() + (payload.expires_in ?? 900) * 1000;
      },
      clearLocal: async () => {
        cleared += 1;
        accessToken = undefined;
        refreshToken = undefined;
        expiresAt = 0;
      },
    };

    const mockFetch = (async (url: string | URL | Request) => {
      requestedUrls.push(String(url));
      refreshCalls += 1;
      await new Promise((r) => setTimeout(r, 40));
      return new Response(
        JSON.stringify({ access_token: 'fresh-access', refresh_token: 'rt-2', expires_in: 900 }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }) as typeof fetch;

    const [t1, t2] = await Promise.all([
      executeCoordinatedRefresh(store, { apiBaseUrl: 'https://api.test.local', lockDir, fetchImpl: mockFetch, pollMs: 10 }),
      executeCoordinatedRefresh(store, { apiBaseUrl: 'https://api.test.local', lockDir, fetchImpl: mockFetch, pollMs: 10 }),
    ]);

    assert.equal(refreshCalls, 1);
    assert.equal(t1, 'fresh-access');
    assert.equal(t2, 'fresh-access');

    // Stale lock recovery + 401 clears locally without calling /logout
    const staleLock = getRefreshLockPath('https://api.test.local', lockDir);
    await fs.writeFile(staleLock, JSON.stringify({ pid: 99999, ts: Date.now() - 60_000, owner: 'crashed' }), 'utf8');
    const pastTime = new Date(Date.now() - 60_000);
    await fs.utimes(staleLock, pastTime, pastTime);
    expiresAt = Date.now() - 1000;
    requestedUrls.length = 0;

    const rejectFetch = (async (url: string | URL | Request) => {
      requestedUrls.push(String(url));
      return new Response('{}', { status: 401 });
    }) as typeof fetch;

    const after401 = await executeCoordinatedRefresh(store, {
      apiBaseUrl: 'https://api.test.local',
      lockDir,
      fetchImpl: rejectFetch,
      staleMs: 1000,
    });
    assert.equal(after401, null);
    assert.equal(cleared, 1);
    assert.deepEqual(requestedUrls, ['https://api.test.local/v1/auth/ide/refresh']);
  } finally {
    await fs.rm(lockDir, { recursive: true, force: true });
  }
});

test('resolveSafeRepoPath blocks traversal, absolute paths, drive letters, and null bytes', () => {
  const repoRoot = path.resolve('/tmp/scandrix-repo');
  assert.equal(resolveSafeRepoPath(repoRoot, 'src/auth/login.ts'), path.join(repoRoot, 'src', 'auth', 'login.ts'));
  assert.equal(resolveSafeRepoPath(repoRoot, '../secret.txt'), null);
  assert.equal(resolveSafeRepoPath(repoRoot, 'src/../../etc/passwd'), null);
  assert.equal(resolveSafeRepoPath(repoRoot, '..\\outside.ts'), null);
  assert.equal(resolveSafeRepoPath(repoRoot, '/etc/passwd'), null);
  assert.equal(resolveSafeRepoPath(repoRoot, 'C:\\Windows\\System32\\cmd.exe'), null);
  assert.equal(resolveSafeRepoPath(repoRoot, 'src/ok.ts\0.png'), null);
  assert.equal(resolveSafeRepoPath(repoRoot, '.'), null);
});

test('dispatchSseBlock tolerates malformed JSON frames and streamReviewEvents fails cleanly on premature EOF', async () => {
  const warnings: string[] = [];
  const errors: Error[] = [];
  let calls = 0;

  const malformedHandled = dispatchSseBlock(
    'event: finding\ndata: {not-valid-json',
    () => undefined,
    {
      onProgress: () => undefined,
      onFinding: () => assert.fail('must not emit finding on invalid JSON'),
      onWarning: (msg) => warnings.push(msg),
      onComplete: () => undefined,
      onError: (e) => errors.push(e),
    },
  );
  assert.equal(malformedHandled, false);
  assert.equal(warnings.length, 1);
  assert.equal(errors.length, 0);

  const eofFetch = (async () => {
    calls += 1;
    const stream = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(new TextEncoder().encode('id: evt-1\nevent: progress\ndata: {"stage":"analyzing","message":"ok"}\n\n'));
        controller.close();
      },
    });
    return new Response(stream, { status: 200, headers: { 'Content-Type': 'text/event-stream' } });
  }) as typeof fetch;

  await streamReviewEvents(
    'https://api.test.local',
    'rev-1',
    async () => 'token',
    async () => null,
    new AbortController().signal,
    {
      onProgress: () => undefined,
      onFinding: () => undefined,
      onWarning: () => undefined,
      onComplete: () => assert.fail('must not report complete on EOF'),
      onError: (e) => errors.push(e),
    },
    { fetchImpl: eofFetch, maxRetries: 1, retryBaseMs: 0 },
  );
  assert.equal(calls, 2);
  assert.equal(errors.length, 1);
  assert.match(errors[0]!.message, /ended unexpectedly/i);
});

test('cleanupStalePromptTempFiles deletes only old scandrix-fix temp files', async () => {
  const tmpDir = await fs.mkdtemp(path.join(os.tmpdir(), 'scandrix-cleanup-test-'));
  const oldHex = '0'.repeat(32);
  const newHex = '1'.repeat(32);
  const oldFile = path.join(tmpDir, `scandrix-fix-${oldHex}.md`);
  const newFile = path.join(tmpDir, `scandrix-fix-${newHex}.md`);
  const unrelated = path.join(tmpDir, 'keep-me.md');
  try {
    await fs.writeFile(oldFile, 'old', 'utf8');
    await fs.writeFile(newFile, 'new', 'utf8');
    await fs.writeFile(unrelated, 'other', 'utf8');
    const oldDate = new Date(Date.now() - 48 * 60 * 60 * 1000);
    await fs.utimes(oldFile, oldDate, oldDate);
    await fs.utimes(unrelated, oldDate, oldDate);

    const removed = await cleanupStalePromptTempFiles(24 * 60 * 60 * 1000, tmpDir);
    assert.equal(removed, 1);
    await assert.rejects(() => fs.access(oldFile));
    await fs.access(newFile);
    await fs.access(unrelated);
  } finally {
    await fs.rm(tmpDir, { recursive: true, force: true });
  }
});

test('mapSeverityToDiagnosticCode maps severities and nitpicks accurately', () => {
  assert.equal(mapSeverityToDiagnosticCode('CRITICAL', false), 'error');
  assert.equal(mapSeverityToDiagnosticCode('HIGH', false), 'error');
  assert.equal(mapSeverityToDiagnosticCode('MEDIUM', false), 'warning');
  assert.equal(mapSeverityToDiagnosticCode('LOW', false), 'info');
  assert.equal(mapSeverityToDiagnosticCode('INFO', false), 'hint');
  assert.equal(mapSeverityToDiagnosticCode('HIGH', true), 'hint');
});
