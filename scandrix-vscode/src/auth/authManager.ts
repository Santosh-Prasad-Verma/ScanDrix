import * as crypto from 'node:crypto';
import * as vscode from 'vscode';
import { getExtensionSettings, normalizeBaseUrl } from '../config/settings';
import type { AuthSessionMeta } from '../types';
import type { ScanDrixUriHandler } from './uriHandler';

const SECRET_ACCESS_TOKEN = 'scandrix.auth.accessToken';
const SECRET_REFRESH_TOKEN = 'scandrix.auth.refreshToken';
const SECRET_EXPIRES_AT = 'scandrix.auth.expiresAt';
const SECRET_SESSION_META = 'scandrix.auth.sessionMeta';

interface PendingPkceAuth {
  state: string;
  codeVerifier: string;
  redirectUri: string;
  apiBaseUrl: string;
  createdAt: number;
}

interface TokenExchangeResponse {
  access_token: string;
  refresh_token: string;
  expires_in: number;
  user: AuthSessionMeta['user'];
  workspace: AuthSessionMeta['workspace'];
  limits: AuthSessionMeta['limits'];
}

export class AuthManager implements vscode.Disposable {
  private pendingPkce: PendingPkceAuth | null = null;
  private refreshInFlight: Promise<string | null> | null = null;
  private disposables: vscode.Disposable[] = [];
  private readonly onDidChangeEmitter = new vscode.EventEmitter<AuthSessionMeta | null>();

  readonly onDidChangeAuth = this.onDidChangeEmitter.event;

  constructor(
    private readonly secrets: vscode.SecretStorage,
    uriHandler: ScanDrixUriHandler,
  ) {
    this.disposables.push(
      this.onDidChangeEmitter,
      uriHandler.onAuthCallback(({ code, state }) => {
        void this.completePkceCallback(code, state);
      }),
    );
  }

  dispose(): void {
    for (const d of this.disposables) {
      d.dispose();
    }
    this.disposables = [];
  }

  getRedirectUri(): string {
    const scheme = vscode.env.uriScheme || 'vscode';
    return `${scheme}://scandrix.scandrix-vscode/auth`;
  }

  async signIn(): Promise<void> {
    const settings = getExtensionSettings();
    const state = crypto.randomBytes(24).toString('base64url');
    const codeVerifier = crypto.randomBytes(48).toString('base64url');
    const codeChallenge = crypto.createHash('sha256').update(codeVerifier).digest('base64url');
    const redirectUri = this.getRedirectUri();

    this.pendingPkce = {
      state,
      codeVerifier,
      redirectUri,
      apiBaseUrl: settings.apiBaseUrl,
      createdAt: Date.now(),
    };

    const authUrl = new URL(`${settings.webBaseUrl}/auth/ide`);
    authUrl.searchParams.set('redirect_uri', redirectUri);
    authUrl.searchParams.set('state', state);
    authUrl.searchParams.set('code_challenge', codeChallenge);
    authUrl.searchParams.set('code_challenge_method', 'S256');

    const externalUri = await vscode.env.asExternalUri(vscode.Uri.parse(authUrl.toString()));
    await vscode.env.openExternal(externalUri);
  }

  async signInWithManualCode(): Promise<void> {
    if (!this.pendingPkce) {
      const choice = await vscode.window.showInformationMessage(
        'Start browser sign-in first to generate a PKCE challenge, or paste an existing code.',
        'Open Browser Sign-In',
        'Cancel',
      );
      if (choice === 'Open Browser Sign-In') {
        await this.signIn();
      }
      return;
    }

    const code = await vscode.window.showInputBox({
      prompt: 'Paste the one-time authorization code shown in your browser',
      placeHolder: 'Authorization code...',
      ignoreFocusOut: true,
      password: true,
    });
    if (!code?.trim()) {
      return;
    }

    await this.completePkceCallback(code.trim(), this.pendingPkce.state);
  }

  async configureSelfHostedAndSignIn(): Promise<void> {
    if (!vscode.workspace.isTrusted) {
      vscode.window.showWarningMessage(
        'Cannot configure a custom self-hosted API URL in an untrusted workspace.',
      );
      return;
    }

    const cfg = vscode.workspace.getConfiguration('scandrix');
    const currentApi = cfg.get<string>('apiBaseUrl', '');
    const apiInput = await vscode.window.showInputBox({
      title: 'Self-Hosted ScanDrix API Base URL',
      prompt: 'Enter your ScanDrix API URL (e.g. https://scandrix-api.internal.company.com)',
      value: currentApi,
      ignoreFocusOut: true,
      validateInput: (val) => {
        if (!val.trim()) {
          return 'API URL is required';
        }
        return normalizeBaseUrl(val)
          ? null
          : 'Enter a valid https:// URL (http:// is allowed only for localhost/127.0.0.1)';
      },
    });
    if (!apiInput) {
      return;
    }

    const currentWeb = cfg.get<string>('webBaseUrl', '');
    const webInput = await vscode.window.showInputBox({
      title: 'Self-Hosted ScanDrix Web Dashboard URL',
      prompt: 'Enter your ScanDrix dashboard URL for PKCE sign-in (leave empty to use API URL)',
      value: currentWeb || apiInput,
      ignoreFocusOut: true,
    });

    await cfg.update('apiBaseUrl', normalizeBaseUrl(apiInput), vscode.ConfigurationTarget.Global);
    if (webInput !== undefined) {
      await cfg.update('webBaseUrl', normalizeBaseUrl(webInput), vscode.ConfigurationTarget.Global);
    }

    await this.signIn();
  }

  async signOut(): Promise<void> {
    this.pendingPkce = null;
    const refreshToken = await this.secrets.get(SECRET_REFRESH_TOKEN);
    if (refreshToken) {
      const { apiBaseUrl } = getExtensionSettings();
      const controller = new AbortController();
      const timeout = setTimeout(() => controller.abort(), 3000);
      try {
        await fetch(`${apiBaseUrl}/v1/auth/ide/logout`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ refresh_token: refreshToken }),
          signal: controller.signal,
        });
      } catch {
        // Best-effort server revocation; always purge local Keychain tokens
      } finally {
        clearTimeout(timeout);
      }
    }
    await Promise.all([
      this.secrets.delete(SECRET_ACCESS_TOKEN),
      this.secrets.delete(SECRET_REFRESH_TOKEN),
      this.secrets.delete(SECRET_EXPIRES_AT),
      this.secrets.delete(SECRET_SESSION_META),
    ]);
    this.onDidChangeEmitter.fire(null);
  }

  async getSessionMeta(): Promise<AuthSessionMeta | null> {
    const raw = await this.secrets.get(SECRET_SESSION_META);
    if (!raw) {
      return null;
    }
    try {
      return JSON.parse(raw) as AuthSessionMeta;
    } catch {
      return null;
    }
  }

  async syncSessionFromBackend(): Promise<AuthSessionMeta | null> {
    const token = await this.getValidAccessToken();
    if (!token) {
      return null;
    }
    const { apiBaseUrl } = getExtensionSettings();
    try {
      const res = await fetch(`${apiBaseUrl}/v1/auth/ide/session`, {
        headers: { Authorization: `Bearer ${token}` },
      });
      if (res.status === 429 || res.status >= 500) {
        // Silent resilience: keep cached session if upstream temporarily rate-limits checks.
        return this.getSessionMeta();
      }
      if (!res.ok) {
        return this.getSessionMeta();
      }
      const meta = (await res.json()) as AuthSessionMeta;
      await this.secrets.store(SECRET_SESSION_META, JSON.stringify(meta));
      this.onDidChangeEmitter.fire(meta);
      return meta;
    } catch {
      return this.getSessionMeta();
    }
  }

  async getValidAccessToken(): Promise<string | null> {
    const [accessToken, expiresAtRaw] = await Promise.all([
      this.secrets.get(SECRET_ACCESS_TOKEN),
      this.secrets.get(SECRET_EXPIRES_AT),
    ]);

    const expiresAt = expiresAtRaw ? Number(expiresAtRaw) : 0;
    const twoMinutes = 120_000;
    if (accessToken && expiresAt > Date.now() + twoMinutes) {
      return accessToken;
    }

    return this.refreshAccessToken();
  }

  async refreshAccessToken(): Promise<string | null> {
    if (this.refreshInFlight) {
      return this.refreshInFlight;
    }
    this.refreshInFlight = (async () => {
      const refreshToken = await this.secrets.get(SECRET_REFRESH_TOKEN);
      if (!refreshToken) {
        return null;
      }
      const { apiBaseUrl } = getExtensionSettings();
      try {
        const res = await fetch(`${apiBaseUrl}/v1/auth/ide/refresh`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ refresh_token: refreshToken }),
        });
        if (res.status === 429 || res.status >= 500) {
          // Transient rate-limit / server error: keep current token if still unexpired.
          const cached = await this.secrets.get(SECRET_ACCESS_TOKEN);
          return cached ?? null;
        }
        if (!res.ok) {
          await this.signOut();
          return null;
        }
        const payload = (await res.json()) as TokenExchangeResponse;
        await this.persistTokens(payload);
        return payload.access_token;
      } catch {
        const cached = await this.secrets.get(SECRET_ACCESS_TOKEN);
        return cached ?? null;
      } finally {
        this.refreshInFlight = null;
      }
    })();

    return this.refreshInFlight;
  }

  private async completePkceCallback(code: string, state: string): Promise<void> {
    const pending = this.pendingPkce;
    if (!pending) {
      vscode.window.showErrorMessage('No active ScanDrix sign-in request found. Please start Sign In again.');
      return;
    }
    if (pending.state !== state) {
      vscode.window.showErrorMessage('ScanDrix sign-in failed: OAuth state mismatch.');
      return;
    }
    if (Date.now() - pending.createdAt > 10 * 60_000) {
      this.pendingPkce = null;
      vscode.window.showErrorMessage('ScanDrix sign-in expired. Please try signing in again.');
      return;
    }

    this.pendingPkce = null;
    try {
      const res = await fetch(`${pending.apiBaseUrl}/v1/auth/ide/exchange`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          code,
          code_verifier: pending.codeVerifier,
          redirect_uri: pending.redirectUri,
        }),
      });
      const data = (await res.json()) as TokenExchangeResponse & { error?: { message?: string } };
      if (!res.ok || !data.access_token) {
        throw new Error(data.error?.message || `Sign-in exchange failed (${res.status})`);
      }
      await this.persistTokens(data);
      vscode.window.showInformationMessage(
        `Signed in to ScanDrix (${data.workspace.name || data.user.email}).`,
      );
    } catch (err) {
      vscode.window.showErrorMessage(
        `ScanDrix sign-in failed: ${err instanceof Error ? err.message : String(err)}`,
      );
    }
  }

  private async persistTokens(payload: TokenExchangeResponse): Promise<void> {
    const expiresAt = Date.now() + Math.max(payload.expires_in || 900, 60) * 1000;
    const meta: AuthSessionMeta = {
      user: payload.user,
      workspace: payload.workspace,
      limits: payload.limits,
    };
    await Promise.all([
      this.secrets.store(SECRET_ACCESS_TOKEN, payload.access_token),
      this.secrets.store(SECRET_REFRESH_TOKEN, payload.refresh_token),
      this.secrets.store(SECRET_EXPIRES_AT, String(expiresAt)),
      this.secrets.store(SECRET_SESSION_META, JSON.stringify(meta)),
    ]);
    this.onDidChangeEmitter.fire(meta);
  }
}
