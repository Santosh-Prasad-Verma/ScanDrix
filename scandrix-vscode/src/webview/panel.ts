import type { ReviewPanelState, ReviewScope } from '../types';

interface VsCodeApi {
  postMessage(msg: unknown): void;
}

declare function acquireVsCodeApi(): VsCodeApi;

const vscodeApi = acquireVsCodeApi();
const root = document.getElementById('app')!;
const logoUri = document.body.dataset.logoUri ?? '';

let currentState: ReviewPanelState | null = null;

window.addEventListener('message', (event: MessageEvent) => {
  const msg = event.data as { type?: string; state?: ReviewPanelState };
  if (msg?.type === 'state' && msg.state) {
    currentState = msg.state;
    render(currentState);
  }
});

vscodeApi.postMessage({ type: 'ready' });

function esc(value: unknown): string {
  return String(value ?? '')
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

function num(value: unknown): number {
  const n = Number(value);
  return Number.isFinite(n) ? Math.trunc(n) : 0;
}

function renderFileListItems(state: ReviewPanelState): string {
  const query = state.searchQuery.trim().toLowerCase();
  const filteredFiles = state.candidates.filter((c) =>
    !query ? true : c.path.toLowerCase().includes(query),
  );
  if (filteredFiles.length === 0) {
    return `<div class="muted">No changed files match current scope.</div>`;
  }
  return filteredFiles
    .map(
      (f) => `
          <label class="file-item" title="${esc(f.path)}">
            <input type="checkbox" class="chk-file" data-path="${esc(f.path)}" ${f.selected ? 'checked' : ''} />
            <span class="file-path">${esc(f.path)}</span>
            <span class="git-letter git-${esc(f.status)}">${esc(f.status)}</span>
          </label>
        `,
    )
    .join('');
}

function bindFileCheckboxes(): void {
  document.querySelectorAll<HTMLInputElement>('.chk-file').forEach((chk) => {
    chk.addEventListener('change', () => {
      vscodeApi.postMessage({
        type: 'toggleFile',
        path: chk.dataset.path ?? '',
        selected: chk.checked,
      });
    });
  });
}

function render(state: ReviewPanelState): void {
  if (!state.signedIn) {
    root.innerHTML = renderSignedOut(state);
    bindSignedOutEvents();
    return;
  }

  // Preserve live input focus and cursor when a state echo arrives while typing in #inp-search.
  const prevSearch = document.getElementById('inp-search') as HTMLInputElement | null;
  const searchWasFocused = prevSearch !== null && document.activeElement === prevSearch;
  const selStart = searchWasFocused ? prevSearch.selectionStart : null;
  const selEnd = searchWasFocused ? prevSearch.selectionEnd : null;

  const activeRepo = state.repos.find((r) => r.rootPath === state.activeRepoRoot) ?? state.repos[0];
  const selectedCount = state.candidates.filter((c) => c.selected).length;
  const usageLabel =
    state.session?.limits.hourly_ide_used !== null && state.session?.limits.hourly_ide_used !== undefined
      ? `${state.session.limits.hourly_ide_used}/${state.session.limits.hourly_ide_limit}/hr`
      : `limit ${state.session?.limits.hourly_ide_limit ?? '-'}/hr`;

  root.innerHTML = `
    <div class="card">
      <div class="row">
        <span class="brand">${logoUri ? `<img src="${esc(logoUri)}" class="brand-logo" alt="ScanDrix" />` : ''}${esc(state.session?.workspace.name || state.session?.user.email || 'ScanDrix')}</span>
        <div class="row" style="gap:4px;">
          ${state.session?.workspace.plan ? `<span class="badge">${esc(state.session.workspace.plan)}</span>` : ''}
          <span class="badge" title="Hourly IDE review usage">${esc(usageLabel)}</span>
          <button id="btn-signout" class="link" title="Sign out">Sign out</button>
        </div>
      </div>
      ${!state.isTrusted ? `<div class="banner warning">Restricted Mode active: custom URLs, auto-review, and agent execution are disabled.</div>` : ''}
    </div>

    ${
      !activeRepo
        ? `<div class="card"><div class="muted">Open a folder with a Git repository to run local reviews.</div></div>`
        : `
    <div class="card">
      <div class="row">
        <span class="muted">Repository</span>
        <div class="row" style="gap:4px;">
          ${activeRepo.worktrees.length > 1 ? `<button id="btn-worktree" class="link">Switch worktree</button>` : ''}
          <button id="btn-refresh" class="link" title="Refresh Git changes">Refresh</button>
        </div>
      </div>
      <select id="sel-repo" ${state.repos.length <= 1 ? 'disabled' : ''}>
        ${state.repos
          .map(
            (r) =>
              `<option value="${esc(r.rootPath)}" ${r.rootPath === activeRepo.rootPath ? 'selected' : ''}>${esc(r.name)} (${esc(r.branch)}${r.isDetached ? ' detached' : ''})</option>`,
          )
          .join('')}
      </select>

      <label class="field">
        <span>Compare against</span>
        <select id="sel-base" ${state.scope === 'uncommitted' ? 'disabled' : ''}>
          <option value="">(HEAD / Working Tree)</option>
          ${activeRepo.branches
            .map((b) => `<option value="${esc(b)}" ${b === state.baseBranch ? 'selected' : ''}>${esc(b)}</option>`)
            .join('')}
        </select>
      </label>

      <label class="field">
        <span>Changes to review</span>
        <div class="seg">
          ${(['all', 'committed', 'uncommitted'] as ReviewScope[])
            .map(
              (sc) =>
                `<button data-scope="${esc(sc)}" class="${state.scope === sc ? 'active' : ''}">${sc === 'all' ? 'All' : sc === 'committed' ? 'Committed' : 'Uncommitted'}</button>`,
            )
            .join('')}
        </div>
      </label>
    </div>

    <div class="card">
      <div class="row">
        <span><strong>${num(selectedCount)}</strong> of ${num(state.candidates.length)} changed file(s)</span>
        <div class="row" style="gap:4px;">
          <button id="btn-select-all" class="link">All</button>
          <button id="btn-select-none" class="link">None</button>
        </div>
      </div>

      <input id="inp-search" type="text" placeholder="Filter changed files..." value="${esc(state.searchQuery)}" />

      <div id="files-list" class="files-list">
        ${renderFileListItems(state)}
      </div>

      ${
        state.reviewRunning
          ? `
        <div class="progress-wrap"><div class="progress-fill" style="width:${Math.max(8, Math.min(100, num(state.progressPercent)))}%"></div></div>
        <div class="muted">${esc(state.progressMessage || 'Reviewing changes...')}</div>
        <button id="btn-cancel" class="danger">Stop Review</button>
      `
          : `
        <div class="row" style="gap:6px;">
          <button id="btn-review" style="flex:1;" ${selectedCount === 0 ? 'disabled' : ''}>Review ${selectedCount > 0 ? `${num(selectedCount)} File(s)` : 'Changes'}</button>
          <button id="btn-review-file" class="secondary" title="Review active editor file">Current File</button>
        </div>
        ${
          state.activeSessionStatus === 'FAILED' || state.activeSessionStatus === 'PARTIAL'
            ? `<button id="btn-retry" class="secondary">Retry Last Review</button>`
            : state.activeSessionStatus === 'PROCESSING'
              ? `<button id="btn-resume" class="secondary">Resume Stream</button>`
              : ''
        }
      `
      }
    </div>
    `
    }

    ${state.statusBanner ? `<div class="banner ${esc(state.statusBanner.kind)}">${esc(state.statusBanner.text)}</div>` : ''}

    <div class="card">
      <div class="row">
        <span class="muted">Issues: <strong>${num(state.findingsCount)}</strong> · Nitpicks: <strong>${num(state.nitpicksCount)}</strong></span>
        <button id="btn-settings" class="link">Settings</button>
      </div>
      <div class="muted">Agent: <strong>${esc(state.agentType)}</strong> · Auto-review: <strong>${esc(state.autoReviewMode)}</strong></div>
    </div>
  `;

  bindSignedInEvents();
  if (searchWasFocused) {
    const nextSearch = document.getElementById('inp-search') as HTMLInputElement | null;
    if (nextSearch) {
      nextSearch.focus();
      if (selStart !== null && selEnd !== null) {
        nextSearch.setSelectionRange(selStart, selEnd);
      }
    }
  }
}

function renderSignedOut(state: ReviewPanelState): string {
  return `
    <div class="card">
      <div class="row">
        <span class="brand">${logoUri ? `<img src="${esc(logoUri)}" class="brand-logo" alt="ScanDrix" />` : ''}ScanDrix AI Review</span>
        <span class="badge">${esc(String(state.region).toUpperCase())}</span>
      </div>
      <div class="muted">Review uncommitted and branch changes locally before opening a PR.</div>

      <label class="field">
        <span>Region</span>
        <select id="sel-region">
          <option value="us" ${state.region === 'us' ? 'selected' : ''}>United States (US)</option>
          <option value="eu" ${state.region === 'eu' ? 'selected' : ''}>Europe (EU)</option>
        </select>
      </label>

      <button id="btn-signin">Sign in to ScanDrix</button>
      <button id="btn-manual-code" class="secondary">Paste code from browser</button>
      <button id="btn-self-hosted" class="secondary" ${!state.isTrusted ? 'disabled' : ''}>Self-hosted URL sign-in</button>
      ${state.customApiBaseUrl ? `<div class="muted">Custom API: ${esc(state.customApiBaseUrl)}</div>` : ''}
      ${!state.isTrusted ? `<div class="banner warning">Untrusted workspace: custom self-hosted URLs are disabled.</div>` : ''}
    </div>
  `;
}

function bindSignedOutEvents(): void {
  document.getElementById('sel-region')?.addEventListener('change', (e) => {
    const val = (e.target as HTMLSelectElement).value === 'eu' ? 'eu' : 'us';
    vscodeApi.postMessage({ type: 'setRegion', region: val });
  });
  document.getElementById('btn-signin')?.addEventListener('click', () => {
    vscodeApi.postMessage({ type: 'signIn' });
  });
  document.getElementById('btn-manual-code')?.addEventListener('click', () => {
    vscodeApi.postMessage({ type: 'signInManualCode' });
  });
  document.getElementById('btn-self-hosted')?.addEventListener('click', () => {
    vscodeApi.postMessage({ type: 'signInSelfHosted' });
  });
}

function bindSignedInEvents(): void {
  document.getElementById('btn-signout')?.addEventListener('click', () => {
    vscodeApi.postMessage({ type: 'signOut' });
  });
  document.getElementById('btn-refresh')?.addEventListener('click', () => {
    vscodeApi.postMessage({ type: 'refreshFiles' });
  });
  document.getElementById('btn-worktree')?.addEventListener('click', () => {
    vscodeApi.postMessage({ type: 'switchWorktree' });
  });
  document.getElementById('sel-repo')?.addEventListener('change', (e) => {
    vscodeApi.postMessage({ type: 'selectRepo', rootPath: (e.target as HTMLSelectElement).value });
  });
  document.getElementById('sel-base')?.addEventListener('change', (e) => {
    vscodeApi.postMessage({ type: 'selectBaseBranch', branch: (e.target as HTMLSelectElement).value });
  });
  document.querySelectorAll<HTMLButtonElement>('button[data-scope]').forEach((btn) => {
    btn.addEventListener('click', () => {
      vscodeApi.postMessage({ type: 'setScope', scope: btn.dataset.scope as ReviewScope });
    });
  });
  document.getElementById('inp-search')?.addEventListener('input', (e) => {
    const query = (e.target as HTMLInputElement).value;
    if (currentState) {
      currentState = { ...currentState, searchQuery: query };
      const listEl = document.getElementById('files-list');
      if (listEl) {
        listEl.innerHTML = renderFileListItems(currentState);
        bindFileCheckboxes();
      }
    }
    vscodeApi.postMessage({ type: 'setSearch', query });
  });
  bindFileCheckboxes();
  document.getElementById('btn-select-all')?.addEventListener('click', () => {
    vscodeApi.postMessage({ type: 'toggleAllFiles', selected: true });
  });
  document.getElementById('btn-select-none')?.addEventListener('click', () => {
    vscodeApi.postMessage({ type: 'toggleAllFiles', selected: false });
  });
  document.getElementById('btn-review')?.addEventListener('click', () => {
    vscodeApi.postMessage({ type: 'startReview' });
  });
  document.getElementById('btn-review-file')?.addEventListener('click', () => {
    vscodeApi.postMessage({ type: 'reviewCurrentFile' });
  });
  document.getElementById('btn-retry')?.addEventListener('click', () => {
    vscodeApi.postMessage({ type: 'retryReview' });
  });
  document.getElementById('btn-resume')?.addEventListener('click', () => {
    vscodeApi.postMessage({ type: 'resumeReview' });
  });
  document.getElementById('btn-cancel')?.addEventListener('click', () => {
    vscodeApi.postMessage({ type: 'cancelReview' });
  });
  document.getElementById('btn-settings')?.addEventListener('click', () => {
    vscodeApi.postMessage({ type: 'openSettings' });
  });
}
