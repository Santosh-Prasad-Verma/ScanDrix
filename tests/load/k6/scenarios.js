// tests/load/k6/scenarios.js
// Staged, per-service k6 load test for the local ScanDrix stack.
//
// Every service gets its own constant-arrival-rate scenario at STAGE_RATE
// requests per second (1000, 5000, 10000, 20000, 50000 ...). Run it through
// tests/load/run_stages.sh, which steps the rate up and stops at the first
// breached threshold.
//
// Secrets are read from the environment only (same convention as
// tests/benchmarks/k6_webhook_burst.js). Nothing is hardcoded.

import http from 'k6/http';
import { check } from 'k6';
import crypto from 'k6/crypto';
import { Counter, Rate, Trend } from 'k6/metrics';
import { htmlReport } from 'https://raw.githubusercontent.com/benc-uk/k6-reporter/main/dist/bundle.js';
import { textSummary } from 'https://jslib.k6.io/k6-summary/0.0.2/index.js';

// ---------------------------------------------------------------- config
const RATE = parseInt(__ENV.STAGE_RATE || '1000', 10); // req/s PER SERVICE
const DURATION = __ENV.STAGE_DURATION || '60s';
const RAMP = __ENV.STAGE_RAMP || '15s';
const SERVICES = (__ENV.SERVICES || 'api,webhooks,billing,worker,db,mail').split(',');

const API = __ENV.API_BASE_URL || 'http://localhost:8080';
const WEBHOOKS = __ENV.WEBHOOKS_BASE_URL || 'http://localhost:8081';
const WORKER = __ENV.WORKER_BASE_URL || 'http://localhost:8082';

// Mail path is bounded: every successful register sends a welcome email, and
// the register limiter exists to stop exactly this. Cap it to a fraction of RATE.
const MAIL_RATE = parseInt(__ENV.MAIL_RATE || String(Math.max(10, Math.floor(RATE / 20))), 10);

const GITHUB_SECRET = __ENV.GITHUB_WEBHOOK_SECRET || '';
const BILLING_SECRET = __ENV.RAZORPAY_WEBHOOK_SECRET || '';

// Refuse to run against anything that is not an explicitly allowed host, so a
// copy-pasted production URL cannot be load-tested by accident.
const ALLOWED = (__ENV.ALLOWED_HOSTS || 'localhost,127.0.0.1').split(',');
[API, WEBHOOKS, WORKER].forEach(function (u) {
  const host = u.replace(/^https?:\/\//, '').split(/[:/]/)[0];
  if (ALLOWED.indexOf(host) === -1) {
    throw new Error('Refusing to load-test non-allowed host: ' + host + ' (set ALLOWED_HOSTS to override)');
  }
});

// ---------------------------------------------------------------- metrics
const errRate = new Rate('app_errors');
const throttled = new Counter('throttled_429');
const serverErrors = new Counter('server_errors_5xx');
const dbReadLatency = new Trend('db_read_latency', true);
const webhookLatency = new Trend('webhook_ingest_latency', true);
const mailRegisterLatency = new Trend('mail_register_latency', true);

// ---------------------------------------------------------------- scenarios
function scenario(exec, rate, vusPerKReq) {
  const pre = Math.max(50, Math.ceil((rate / 1000) * vusPerKReq));
  return {
    executor: 'ramping-arrival-rate',
    exec: exec,
    startRate: Math.max(1, Math.floor(rate / 10)),
    timeUnit: '1s',
    preAllocatedVUs: pre,
    maxVUs: pre * 4,
    stages: [
      { target: rate, duration: RAMP },
      { target: rate, duration: DURATION },
    ],
    gracefulStop: '15s',
  };
}

const all = {
  api:      scenario('apiMix', RATE, 100),
  webhooks: scenario('webhookIngest', RATE, 100),
  billing:  scenario('billingWebhook', RATE, 100),
  worker:   scenario('workerHealth', RATE, 60),
  db:       scenario('dbReads', RATE, 150),
  mail:     scenario('mailRegister', MAIL_RATE, 150),
};

const scenarios = {};
SERVICES.forEach(function (s) { if (all[s]) { scenarios[s] = all[s]; } });

export const options = {
  scenarios: scenarios,
  discardResponseBodies: true,
  noConnectionReuse: false,
  thresholds: {
    // Hard gates: run_stages.sh stops stepping up when any of these breach.
    'http_req_failed{scenario:api}': ['rate<0.01'],
    'http_req_failed{scenario:webhooks}': ['rate<0.01'],
    'http_req_failed{scenario:billing}': ['rate<0.01'],
    'http_req_failed{scenario:worker}': ['rate<0.01'],
    'http_req_duration{scenario:api}': ['p(95)<500', 'p(99)<1500'],
    'http_req_duration{scenario:webhooks}': ['p(95)<250', 'p(99)<800'],
    'http_req_duration{scenario:billing}': ['p(95)<250', 'p(99)<800'],
    'http_req_duration{scenario:worker}': ['p(95)<100', 'p(99)<400'],
    'http_req_duration{scenario:db}': ['p(95)<800', 'p(99)<2000'],
    server_errors_5xx: ['count<1'],
    // Dropped iterations mean the generator or target could not sustain the rate.
    dropped_iterations: ['count<' + Math.max(10, Math.floor(RATE * 0.01))],
  },
};

// ---------------------------------------------------------------- helpers
function track(res) {
  if (res.status === 429) { throttled.add(1); }
  if (res.status >= 500) { serverErrors.add(1); }
}

function hmacHex(secret, body) {
  return crypto.hmac('sha256', secret, body, 'hex');
}

function uniq() {
  return __VU + '-' + __ITER + '-' + Date.now().toString(36);
}

// ---------------------------------------------------------------- setup
// One real user for authenticated scenarios (api + db). Created once, so the
// register limiter and the mail path are not part of the authenticated load.
export function setup() {
  const nonce = Date.now().toString(36);
  const email = 'load.' + nonce + '@scandrix.internal';
  const password = 'Load-' + nonce + '-Zq7!x';
  const res = http.post(API + '/api/v1/auth/register',
    JSON.stringify({ email: email, password: password, workspace_name: 'load-' + nonce }),
    { headers: { 'Content-Type': 'application/json' }, responseType: 'text' });
  if (res.status !== 201) {
    throw new Error('setup: register failed with ' + res.status + ' ' + res.body);
  }
  const body = res.json();
  if (!body.accessToken) {
    throw new Error('setup: no accessToken (is REQUIRE_EMAIL_VERIFICATION enabled?)');
  }
  return { token: body.accessToken, email: email, password: password };
}

// ---------------------------------------------------------------- scenarios
export function apiMix(data) {
  const r = Math.random();
  let res;
  if (r < 0.4) {
    res = http.get(API + '/livez', { tags: { name: 'GET /livez' } });
  } else if (r < 0.6) {
    res = http.get(API + '/api/v1/billing/plans', { tags: { name: 'GET /billing/plans' } });
  } else if (r < 0.9) {
    res = http.get(API + '/api/v1/auth/me', {
      headers: { Authorization: 'Bearer ' + data.token },
      tags: { name: 'GET /auth/me' },
    });
  } else {
    res = http.post(API + '/api/v1/auth/login',
      JSON.stringify({ email: data.email, password: data.password }),
      { headers: { 'Content-Type': 'application/json' }, tags: { name: 'POST /auth/login' } });
  }
  track(res);
  errRate.add(res.status >= 400 && res.status !== 429);
  check(res, { 'api status < 400': function (x) { return x.status < 400; } });
}

export function webhookIngest() {
  if (!GITHUB_SECRET) { throw new Error('GITHUB_WEBHOOK_SECRET is required for the webhooks scenario'); }
  const pr = Math.floor(Math.random() * 1e6);
  const payload = JSON.stringify({
    action: 'opened',
    number: pr,
    pull_request: { id: pr, number: pr, title: 'load ' + pr,
      head: { sha: 'sha-head-' + pr }, base: { sha: 'sha-base-0' }, user: { login: 'load-user' } },
    repository: { id: 990182, full_name: 'scandrix/load-repo' },
  });
  const res = http.post(WEBHOOKS + '/webhooks/github', payload, {
    headers: {
      'Content-Type': 'application/json',
      'X-GitHub-Event': 'pull_request',
      'X-GitHub-Delivery': 'k6-' + uniq(),
      'X-Hub-Signature-256': 'sha256=' + hmacHex(GITHUB_SECRET, payload),
    },
    tags: { name: 'POST /webhooks/github' },
  });
  track(res);
  webhookLatency.add(res.timings.duration);
  errRate.add(res.status !== 200 && res.status !== 202 && res.status !== 429);
  check(res, { 'webhook accepted': function (x) { return x.status === 200 || x.status === 202; } });
}

export function billingWebhook() {
  if (!BILLING_SECRET) { throw new Error('RAZORPAY_WEBHOOK_SECRET is required for the billing scenario'); }
  const payload = JSON.stringify({
    event: 'subscription.charged',
    payload: { payment: { entity: { id: 'pay_load_' + uniq(), amount: 49900, currency: 'USD', status: 'captured' } } },
  });
  const res = http.post(API + '/api/v1/webhooks/billing/webhook', payload, {
    headers: {
      'Content-Type': 'application/json',
      'X-Razorpay-Signature': hmacHex(BILLING_SECRET, payload),
      'X-Razorpay-Event-Id': 'evt_load_' + uniq(),
    },
    tags: { name: 'POST /webhooks/billing/webhook' },
  });
  track(res);
  errRate.add(res.status >= 400 && res.status !== 429);
  check(res, { 'billing webhook accepted': function (x) { return x.status === 200; } });
}

export function workerHealth() {
  const res = http.get(WORKER + '/livez', { tags: { name: 'GET worker /livez' } });
  track(res);
  errRate.add(res.status >= 400);
  check(res, { 'worker live': function (x) { return x.status === 200; } });
}

export function dbReads(data) {
  // Authenticated reads that go through the auth middleware and Postgres.
  const h = { headers: { Authorization: 'Bearer ' + data.token } };
  const r = Math.random();
  const res = r < 0.5
    ? http.get(API + '/api/v1/teams', Object.assign({ tags: { name: 'GET /teams' } }, h))
    : http.get(API + '/api/v1/auth/me', Object.assign({ tags: { name: 'GET /auth/me (db)' } }, h));
  track(res);
  dbReadLatency.add(res.timings.duration);
  errRate.add(res.status >= 400 && res.status !== 429);
  check(res, { 'db read ok': function (x) { return x.status === 200; } });
}

// Bounded on purpose: each successful register writes workspace + user rows
// and sends a welcome email through SMTP_HOST (point it at the Mailpit sink).
export function mailRegister() {
  const n = uniq();
  const res = http.post(API + '/api/v1/auth/register',
    JSON.stringify({
      email: 'mail.' + n + '@scandrix.internal',
      password: 'Mail-' + n + '-Zq7!x',
      workspace_name: 'mail-' + n,
    }),
    { headers: { 'Content-Type': 'application/json' }, tags: { name: 'POST /auth/register (mail)' } });
  track(res);
  mailRegisterLatency.add(res.timings.duration);
  errRate.add(res.status !== 201 && res.status !== 429);
  check(res, { 'register created': function (x) { return x.status === 201; } });
}

export function handleSummary(data) {
  const out = {
    stdout: textSummary(data, { indent: ' ', enableColors: false }),
  };
  const dir = __ENV.RESULTS_DIR || 'tests/load/results';
  out[dir + '/stage-' + RATE + '.json'] = JSON.stringify(data, null, 2);
  out[dir + '/stage-' + RATE + '.html'] = htmlReport(data);
  return out;
}