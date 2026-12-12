// tests/benchmarks/k6_webhook_burst.js
// k6 Load Test Script for ScanDrix High-Velocity Webhook Ingestion (2,500 req/sec)

import http from 'k6/http';
import { check, sleep } from 'k6';
import crypto from 'k6/crypto';

export const options = {
  scenarios: {
    webhook_burst: {
      executor: 'constant-arrival-rate',
      rate: 2500,               // 2,500 req/sec target
      timeUnit: '1s',
      duration: '60s',           // 1 minute duration
      preAllocatedVUs: 100,
      maxVUs: 300,
    },
  },
  thresholds: {
    http_req_failed: ['rate==0'],        // 0% error rate
    http_req_duration: ['p(95)<45'],     // p95 latency < 45ms
    http_req_duration: ['p(99)<100'],    // p99 latency < 100ms
  },
};

const WEBHOOK_SECRET = __ENV.GITHUB_WEBHOOK_SECRET || __ENV.WEBHOOK_SECRET || (() => {
  throw new Error("Missing required GITHUB_WEBHOOK_SECRET in .env (Master Rule 1.1)");
})();
const TARGET_URL = __ENV.TARGET_URL || 'http://localhost:8080/webhooks/github';

export default function () {
  const prId = Math.floor(Math.random() * 100000);
  const deliveryId = `k6-delivery-${__VU}-${__ITER}-${Date.now()}`;

  const payload = JSON.stringify({
    action: 'opened',
    pull_request: {
      id: prId,
      number: prId,
      title: `k6 Automated PR #${prId}`,
      head: { sha: `sha-head-${prId}` },
      base: { sha: 'sha-base-0000' },
      user: { login: `dev-user-${__VU}` }
    },
    repository: {
      full_name: 'scandrix/enterprise-repo'
    }
  });

  const signature = 'sha256=' + crypto.hmac('sha256', WEBHOOK_SECRET, payload, 'hex');

  const params = {
    headers: {
      'Content-Type': 'application/json',
      'X-GitHub-Event': 'pull_request',
      'X-GitHub-Delivery': deliveryId,
      'X-Hub-Signature-256': signature,
    },
  };

  const res = http.post(TARGET_URL, payload, params);

  check(res, {
    'status is 200 or 202': (r) => r.status === 200 || r.status === 202,
    'latency under 45ms': (r) => r.timings.duration < 45,
  });
}
