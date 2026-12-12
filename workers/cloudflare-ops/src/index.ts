import {
  WorkflowEntrypoint,
  type WorkflowEvent,
  type WorkflowStep,
} from "cloudflare:workers";

export interface Env {
  SCANDRIX_OPS_WORKFLOW: Workflow;
  SCANDRIX_WEBHOOK_ORIGIN: string;
  CLOUDFLARE_WORKFLOW_CALLBACK_SECRET?: string;
}

export interface OpsWorkflowParams {
  action: "repo_reindex" | "trial_nurturing" | "watchdog_sweep";
  workspace_id?: string;
  repo_id?: string;
  repo_name?: string;
  head_sha?: string;
  email?: string;
  chunk_size?: number;
  metadata?: Record<string, unknown>;
}

async function signPayload(secret: string, tsSec: string, body: string): Promise<string> {
  const key = await crypto.subtle.importKey(
    "raw",
    new TextEncoder().encode(secret),
    { name: "HMAC", hash: "SHA-256" },
    false,
    ["sign"]
  );
  const sigBuf = await crypto.subtle.sign(
    "HMAC",
    key,
    new TextEncoder().encode(`${tsSec}.${body}`)
  );
  const hex = Array.from(new Uint8Array(sigBuf))
    .map((b) => b.toString(16).padStart(2, "0"))
    .join("");
  return `v1=${hex}`;
}

async function postSignedCallback(
  env: Env,
  payload: Record<string, unknown>
): Promise<void> {
  const secret = (env.CLOUDFLARE_WORKFLOW_CALLBACK_SECRET || "").trim();
  if (!secret) {
    throw new Error("CLOUDFLARE_WORKFLOW_CALLBACK_SECRET is not set in Worker environment");
  }
  const origin = (env.SCANDRIX_WEBHOOK_ORIGIN || "").trim().replace(/\/+$/, "");
  if (!origin) {
    throw new Error("SCANDRIX_WEBHOOK_ORIGIN is not configured");
  }

  const tsSec = String(Math.floor(Date.now() / 1000));
  const rawBody = JSON.stringify(payload);
  const signature = await signPayload(secret, tsSec, rawBody);

  const res = await fetch(`${origin}/webhooks/cloudflare-workflow`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      "X-ScanDrix-Workflow-Timestamp": tsSec,
      "X-ScanDrix-Workflow-Signature": signature,
    },
    body: rawBody,
  });

  if (!res.ok) {
    throw new Error(`Callback failed with HTTP ${res.status}`);
  }
}

export class ScanDrixOpsWorkflow extends WorkflowEntrypoint<Env, OpsWorkflowParams> {
  async run(event: WorkflowEvent<OpsWorkflowParams>, step: WorkflowStep): Promise<void> {
    const params = event.payload;

    if (params.action === "repo_reindex") {
      const chunkSize = params.chunk_size && params.chunk_size > 0 ? params.chunk_size : 250;
      await step.do(
        "dispatch-symbol-index-refresh",
        {
          retries: { limit: 4, delay: "10 seconds", backoff: "exponential" },
          timeout: "30 seconds",
        },
        async () => {
          await postSignedCallback(this.env, {
            event: "workflow.repo_reindex",
            workspace_id: params.workspace_id,
            repo_id: params.repo_id,
            repo_name: params.repo_name,
            head_sha: params.head_sha,
            chunk_size: chunkSize,
            metadata: params.metadata ?? {},
          });
        }
      );
      return;
    }

    if (params.action === "trial_nurturing") {
      await step.do(
        "onboarding-day-0-check",
        {
          retries: { limit: 3, delay: "30 seconds", backoff: "exponential" },
        },
        async () => {
          await postSignedCallback(this.env, {
            event: "workflow.trial_nurturing",
            stage: "day_0_welcome",
            workspace_id: params.workspace_id,
            email: params.email,
            metadata: params.metadata ?? {},
          });
        }
      );

      await step.sleep("wait-for-day-3-activation", "3 days");

      await step.do(
        "onboarding-day-3-nudge",
        {
          retries: { limit: 3, delay: "30 seconds", backoff: "exponential" },
        },
        async () => {
          await postSignedCallback(this.env, {
            event: "workflow.trial_nurturing",
            stage: "day_3_check",
            workspace_id: params.workspace_id,
            email: params.email,
            metadata: params.metadata ?? {},
          });
        }
      );

      await step.sleep("wait-for-day-11-expiring", "8 days");

      await step.do(
        "onboarding-day-11-trial-expiring",
        {
          retries: { limit: 3, delay: "30 seconds", backoff: "exponential" },
        },
        async () => {
          await postSignedCallback(this.env, {
            event: "billing.trial_expiring",
            stage: "day_11_expiring",
            workspace_id: params.workspace_id,
            daysRemaining: 3,
            email: params.email,
          });
        }
      );
      return;
    }

    if (params.action === "watchdog_sweep") {
      await step.do(
        "trigger-stalled-lease-and-dunning-sweep",
        {
          retries: { limit: 3, delay: "15 seconds", backoff: "exponential" },
        },
        async () => {
          await postSignedCallback(this.env, {
            event: "workflow.watchdog_sweep",
            workspace_id: params.workspace_id,
            metadata: params.metadata ?? {},
          });
        }
      );
    }
  }
}

const workerHandler: ExportedHandler<Env> = {
  async scheduled(_controller, env) {
    await env.SCANDRIX_OPS_WORKFLOW.create({
      id: `watchdog-${Math.floor(Date.now() / 60000)}`,
      params: { action: "watchdog_sweep" },
    });
  },
  async fetch(request) {
    if (new URL(request.url).pathname === "/healthz") {
      return new Response("ok", { status: 200 });
    }
    return new Response("ScanDrix Cloudflare Ops Worker", { status: 200 });
  },
};

export default workerHandler;
