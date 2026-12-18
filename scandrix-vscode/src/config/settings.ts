import * as vscode from 'vscode';
import type { AccountRegion, AgentType, AutoReviewMode } from '../types';
import { normalizeBaseUrl } from './urlPolicy';

export { normalizeBaseUrl };

export interface ResolvedExtensionSettings {
  isTrusted: boolean;
  region: AccountRegion;
  apiBaseUrl: string;
  webBaseUrl: string;
  customApiBaseUrl: string;
  respectGitIgnore: boolean;
  autoReviewMode: AutoReviewMode;
  agentType: AgentType;
  autoStartTask: boolean;
  completionNotifications: boolean;
  reviewCompletionSound: boolean;
}

const REGION_DEFAULTS: Record<AccountRegion, { apiBaseUrl: string; webBaseUrl: string }> = {
  us: {
    apiBaseUrl: 'https://api.scandrix.dev',
    webBaseUrl: 'https://app.scandrix.dev',
  },
  eu: {
    apiBaseUrl: 'https://eu.api.scandrix.dev',
    webBaseUrl: 'https://eu.app.scandrix.dev',
  },
};

function readTrustAware<T>(
  cfg: vscode.WorkspaceConfiguration,
  key: string,
  fallback: T,
  restrictInUntrusted: boolean,
): T {
  if (restrictInUntrusted && !vscode.workspace.isTrusted) {
    const inspected = cfg.inspect<T>(key);
    return inspected?.globalValue ?? inspected?.defaultValue ?? fallback;
  }
  return cfg.get<T>(key, fallback);
}

export function getExtensionSettings(): ResolvedExtensionSettings {
  const cfg = vscode.workspace.getConfiguration('scandrix');
  const isTrusted = vscode.workspace.isTrusted;

  const rawRegion = readTrustAware<string>(cfg, 'accountRegion', 'us', false);
  const region: AccountRegion = rawRegion === 'eu' ? 'eu' : 'us';

  const customApi = isTrusted
    ? normalizeBaseUrl(readTrustAware<string>(cfg, 'apiBaseUrl', '', true))
    : '';
  const customWeb = isTrusted
    ? normalizeBaseUrl(readTrustAware<string>(cfg, 'webBaseUrl', '', true))
    : '';

  const defaults = REGION_DEFAULTS[region];
  const apiBaseUrl = customApi || defaults.apiBaseUrl;
  const webBaseUrl = customWeb || (customApi ? customApi : defaults.webBaseUrl);

  return {
    isTrusted,
    region,
    apiBaseUrl,
    webBaseUrl,
    customApiBaseUrl: customApi,
    respectGitIgnore: readTrustAware<boolean>(cfg, 'respectGitIgnore', true, false),
    autoReviewMode: isTrusted
      ? readTrustAware<AutoReviewMode>(cfg, 'autoReviewMode', 'prompt', true)
      : 'disabled',
    agentType: isTrusted
      ? readTrustAware<AgentType>(cfg, 'agentType', 'native', true)
      : 'clipboard',
    autoStartTask: isTrusted
      ? readTrustAware<boolean>(cfg, 'autoStartTask', false, true)
      : false,
    completionNotifications: readTrustAware<boolean>(cfg, 'completionNotifications', true, false),
    reviewCompletionSound: readTrustAware<boolean>(cfg, 'reviewCompletionSound', false, false),
  };
}
