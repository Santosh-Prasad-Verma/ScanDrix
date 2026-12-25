import * as crypto from 'node:crypto';
import * as vscode from 'vscode';
import type { ReviewPanelState, ReviewScope } from '../types';

export type WebviewAction =
  | { type: 'ready' }
  | { type: 'signIn' }
  | { type: 'signInManualCode' }
  | { type: 'signInSelfHosted' }
  | { type: 'signOut' }
  | { type: 'setRegion'; region: 'us' | 'eu' }
  | { type: 'selectRepo'; rootPath: string }
  | { type: 'switchWorktree' }
  | { type: 'selectBaseBranch'; branch: string }
  | { type: 'setScope'; scope: ReviewScope }
  | { type: 'setSearch'; query: string }
  | { type: 'toggleFile'; path: string; selected: boolean }
  | { type: 'toggleAllFiles'; selected: boolean }
  | { type: 'startReview' }
  | { type: 'reviewCurrentFile' }
  | { type: 'retryReview' }
  | { type: 'resumeReview' }
  | { type: 'cancelReview' }
  | { type: 'openSettings' }
  | { type: 'refreshFiles' };

export class ReviewWebviewProvider implements vscode.WebviewViewProvider {
  private view: vscode.WebviewView | null = null;
  private latestState: ReviewPanelState | null = null;
  private readonly onActionEmitter = new vscode.EventEmitter<WebviewAction>();

  readonly onDidReceiveAction = this.onActionEmitter.event;

  constructor(private readonly extensionUri: vscode.Uri) {}

  resolveWebviewView(webviewView: vscode.WebviewView): void {
    this.view = webviewView;
    webviewView.webview.options = {
      enableScripts: true,
      localResourceRoots: [
        vscode.Uri.joinPath(this.extensionUri, 'dist'),
        vscode.Uri.joinPath(this.extensionUri, 'resources'),
      ],
    };
    webviewView.webview.html = this.buildHtml(webviewView.webview);

    webviewView.webview.onDidReceiveMessage((msg: WebviewAction) => {
      this.onActionEmitter.fire(msg);
    });

    webviewView.onDidDispose(() => {
      if (this.view === webviewView) {
        this.view = null;
      }
    });

    if (this.latestState) {
      this.postState(this.latestState);
    }
  }

  postState(state: ReviewPanelState): void {
    this.latestState = state;
    if (this.view) {
      void this.view.webview.postMessage({ type: 'state', state });
    }
  }

  private buildHtml(webview: vscode.Webview): string {
    const scriptUri = webview.asWebviewUri(vscode.Uri.joinPath(this.extensionUri, 'dist', 'webview.js'));
    const logoUri = webview.asWebviewUri(vscode.Uri.joinPath(this.extensionUri, 'resources', 'icon.png'));
    const nonce = crypto.randomBytes(16).toString('base64');

    return `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8" />
<meta name="viewport" content="width=device-width, initial-scale=1.0" />
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; img-src ${webview.cspSource}; style-src 'nonce-${nonce}'; script-src 'nonce-${nonce}';" />
<title>ScanDrix Review</title>
<style nonce="${nonce}">
  :root {
    --radius: 6px;
    --border: var(--vscode-panel-border, rgba(128,128,128,0.22));
    --muted: var(--vscode-descriptionForeground, #8c8c8c);
    --surface: var(--vscode-editorWidget-background, rgba(128,128,128,0.08));
    --accent: #f97316;
  }
  * { box-sizing: border-box; }
  body {
    margin: 0;
    padding: 10px;
    font-family: var(--vscode-font-family);
    font-size: var(--vscode-font-size);
    color: var(--vscode-foreground);
    background: transparent;
  }
  .stack { display: flex; flex-direction: column; gap: 10px; }
  .card {
    border: 1px solid var(--border);
    border-radius: var(--radius);
    background: var(--surface);
    padding: 10px;
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .row { display: flex; align-items: center; justify-content: space-between; gap: 6px; flex-wrap: wrap; }
  .brand { font-weight: 700; letter-spacing: -0.01em; display: flex; align-items: center; gap: 6px; }
  .brand-logo { width: 16px; height: 16px; object-fit: contain; border-radius: 3px; flex-shrink: 0; }
  .badge {
    font-size: 11px;
    padding: 2px 6px;
    border-radius: 999px;
    background: var(--vscode-badge-background);
    color: var(--vscode-badge-foreground);
    white-space: nowrap;
  }
  .muted { color: var(--muted); font-size: 11px; }
  button {
    border: 1px solid transparent;
    border-radius: 4px;
    padding: 6px 10px;
    font-family: inherit;
    font-size: 12px;
    cursor: pointer;
    color: var(--vscode-button-foreground);
    background: var(--vscode-button-background);
    display: inline-flex;
    align-items: center;
    justify-content: center;
    gap: 5px;
  }
  button:hover:not(:disabled) { background: var(--vscode-button-hoverBackground); }
  button:disabled { opacity: 0.55; cursor: not-allowed; }
  button.secondary {
    background: var(--vscode-button-secondaryBackground);
    color: var(--vscode-button-secondaryForeground);
  }
  button.secondary:hover:not(:disabled) { background: var(--vscode-button-secondaryHoverBackground); }
  button.danger {
    background: var(--vscode-inputValidation-errorBackground, #5a1d1d);
    border-color: var(--vscode-inputValidation-errorBorder, #be1100);
    color: #fff;
  }
  button.link {
    background: transparent;
    color: var(--vscode-textLink-foreground);
    padding: 2px 4px;
    font-size: 11px;
  }
  select, input[type="text"] {
    width: 100%;
    padding: 5px 7px;
    border-radius: 4px;
    border: 1px solid var(--vscode-input-border, var(--border));
    background: var(--vscode-input-background);
    color: var(--vscode-input-foreground);
    font-family: inherit;
    font-size: 12px;
  }
  .seg {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    border: 1px solid var(--border);
    border-radius: 4px;
    overflow: hidden;
  }
  .seg button {
    border-radius: 0;
    background: transparent;
    color: var(--muted);
    padding: 5px 4px;
    font-size: 11px;
  }
  .seg button.active {
    background: var(--vscode-button-background);
    color: var(--vscode-button-foreground);
    font-weight: 600;
  }
  .files-list {
    max-height: 220px;
    overflow-y: auto;
    display: flex;
    flex-direction: column;
    gap: 3px;
    border-top: 1px solid var(--border);
    padding-top: 6px;
  }
  .file-item {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 3px 4px;
    border-radius: 4px;
    font-size: 12px;
    min-width: 0;
  }
  .file-item:hover { background: var(--vscode-list-hoverBackground); }
  .file-path {
    flex: 1;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .git-letter {
    font-family: var(--vscode-editor-font-family, monospace);
    font-size: 11px;
    font-weight: 700;
    min-width: 14px;
    text-align: center;
  }
  .git-M { color: #e2c08d; }
  .git-A, .git-U { color: #73c991; }
  .git-D { color: #c74e39; }
  .git-R { color: #4fc1ff; }
  .progress-wrap {
    height: 4px;
    width: 100%;
    border-radius: 999px;
    background: rgba(128,128,128,0.2);
    overflow: hidden;
  }
  .progress-fill {
    height: 100%;
    background: var(--accent);
    transition: width 0.2s ease;
  }
  .banner {
    padding: 7px 9px;
    border-radius: 4px;
    font-size: 11px;
    line-height: 1.4;
    border: 1px solid var(--border);
  }
  .banner.warning { border-color: var(--vscode-editorWarning-foreground); }
  .banner.error { border-color: var(--vscode-errorForeground); }
  .banner.success { border-color: #73c991; }
  label.field { display: flex; flex-direction: column; gap: 3px; font-size: 11px; color: var(--muted); }
</style>
</head>
<body data-logo-uri="${logoUri}">
  <div id="app" class="stack">
    <div class="muted">Loading ScanDrix Review Panel...</div>
  </div>
  <script nonce="${nonce}" src="${scriptUri}"></script>
</body>
</html>`;
  }
}
