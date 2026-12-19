import type { IdeFinding } from '../types';

export interface StreamHandlers {
  onProgress: (stage: string, message: string, completedFiles: number, totalFiles: number) => void;
  onFinding: (finding: IdeFinding) => void;
  onWarning: (message: string) => void;
  onComplete: (summary: { review_id: string; status: string; findings_count: number; nitpicks_count: number; duration_ms: number }) => void;
  onError: (err: Error) => void;
}

export async function streamReviewEvents(
  baseUrl: string,
  reviewId: string,
  getAccessToken: () => Promise<string | null>,
  refreshAccessToken: () => Promise<string | null>,
  signal: AbortSignal,
  handlers: StreamHandlers,
): Promise<void> {
  let lastEventId: string | undefined;
  let attempt = 0;
  let refreshedOn401 = false;
  const maxRetries = 4;

  while (!signal.aborted) {
    try {
      const accessToken = await getAccessToken();
      if (!accessToken) {
        throw new Error('Non-retryable stream error (401)');
      }

      const headers: Record<string, string> = {
        Authorization: `Bearer ${accessToken}`,
        Accept: 'text/event-stream',
        'Cache-Control': 'no-cache',
      };
      if (lastEventId) {
        headers['Last-Event-ID'] = lastEventId;
      }

      const res = await fetch(`${baseUrl}/v1/ide/reviews/${encodeURIComponent(reviewId)}/stream`, {
        method: 'GET',
        headers,
        signal,
      });

      if (res.status === 401 && !refreshedOn401) {
        refreshedOn401 = true;
        const freshToken = await refreshAccessToken();
        if (freshToken) {
          continue;
        }
      }

      if (!res.ok || !res.body) {
        if (res.status === 401 || res.status === 403 || res.status === 404) {
          throw new Error(`Non-retryable stream error (${res.status})`);
        }
        throw new Error(`Transient stream HTTP ${res.status}`);
      }

      refreshedOn401 = false;
      attempt = 0;
      const reader = res.body.getReader();
      const decoder = new TextDecoder('utf-8');
      let buffer = '';

      while (true) {
        const { done, value } = await reader.read();
        if (done) {
          return;
        }
        buffer += decoder.decode(value, { stream: true }).replace(/\r\n/g, '\n');

        let splitIdx: number;
        while ((splitIdx = buffer.indexOf('\n\n')) !== -1) {
          const rawBlock = buffer.slice(0, splitIdx);
          buffer = buffer.slice(splitIdx + 2);

          const finished = dispatchSseBlock(rawBlock, (id) => {
            lastEventId = id;
          }, handlers);
          if (finished) {
            reader.cancel().catch(() => undefined);
            return;
          }
        }
      }
    } catch (err) {
      if (signal.aborted) {
        return;
      }
      const message = err instanceof Error ? err.message : String(err);
      if (message.startsWith('Non-retryable') || attempt >= maxRetries) {
        handlers.onError(err instanceof Error ? err : new Error(message));
        return;
      }
      attempt++;
      await new Promise((r) => setTimeout(r, Math.min(1000 * 2 ** attempt, 10_000)));
    }
  }
}

export function dispatchSseBlock(
  rawBlock: string,
  setLastId: (id: string) => void,
  handlers: StreamHandlers,
): boolean {
  let eventType = 'message';
  const dataLines: string[] = [];

  for (const line of rawBlock.split('\n')) {
    if (!line || line.startsWith(':')) {
      continue;
    }
    if (line.startsWith('id:')) {
      setLastId(line.slice(3).trim());
    } else if (line.startsWith('event:')) {
      eventType = line.slice(6).trim();
    } else if (line.startsWith('data:')) {
      dataLines.push(line.slice(5).trimStart());
    }
  }

  if (dataLines.length === 0) {
    return false;
  }

  const payload = JSON.parse(dataLines.join('\n')) as Record<string, unknown>;
  switch (eventType) {
    case 'progress':
      handlers.onProgress(
        String(payload.stage ?? 'analyzing'),
        String(payload.message ?? ''),
        Number(payload.completed_files ?? 0),
        Number(payload.total_files ?? 0),
      );
      return false;
    case 'finding': {
      const suggestionRaw = payload.suggestion as { before_hash?: string; replacement?: string } | undefined;
      const finding: IdeFinding = {
        id: String(payload.id ?? ''),
        reviewId: String(payload.review_id ?? ''),
        filePath: String(payload.file_path ?? ''),
        startLine: Number(payload.start_line ?? 1),
        endLine: Number(payload.end_line ?? 1),
        severity: (String(payload.severity ?? 'MEDIUM').toUpperCase() as IdeFinding['severity']),
        category: String(payload.category ?? 'Code Quality'),
        isNitpick: Boolean(payload.is_nitpick),
        title: String(payload.title ?? 'Review Finding'),
        bodyMarkdown: String(payload.body_markdown ?? ''),
        fixPrompt: String(payload.fix_prompt ?? ''),
        suggestion: suggestionRaw?.replacement
          ? {
              beforeHash: String(suggestionRaw.before_hash ?? ''),
              replacement: String(suggestionRaw.replacement),
            }
          : undefined,
        beforeText: typeof payload.before_text === 'string' ? payload.before_text : undefined,
        afterText: typeof payload.after_text === 'string' ? payload.after_text : undefined,
        status: 'open',
      };
      handlers.onFinding(finding);
      return false;
    }
    case 'warning':
      handlers.onWarning(String(payload.message ?? 'Review warning'));
      return false;
    case 'complete':
      handlers.onComplete({
        review_id: String(payload.review_id ?? ''),
        status: String(payload.status ?? 'COMPLETED'),
        findings_count: Number(payload.findings_count ?? 0),
        nitpicks_count: Number(payload.nitpicks_count ?? 0),
        duration_ms: Number(payload.duration_ms ?? 0),
      });
      return true;
    case 'error':
      handlers.onError(new Error(String(payload.message ?? 'Review failed')));
      return true;
    default:
      return false;
  }
}
