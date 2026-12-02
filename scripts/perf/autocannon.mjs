#!/usr/bin/env node
import { spawnSync } from "node:child_process";
import http from "node:http";
import https from "node:https";
import { performance } from "node:perf_hooks";

const args = process.argv.slice(2);
if (args.includes("--help") || args.includes("-h")) {
  console.log(`ScanDrix API Load Test (autocannon wrapper + built-in fallback)

Environment / Options:
  API_BASE_URL   Target API origin (default: http://127.0.0.1:8080)
  AUTH_TOKEN     Optional Bearer JWT for authenticated endpoints (never printed)
  CONNECTIONS    Concurrent connections (default: 20)
  DURATION       Duration in seconds per endpoint (default: 10)
  PIPELINING     HTTP pipelining factor for npx autocannon (default: 1)
  ROUTES         Comma-separated routes (default: /healthz,/readyz,/api/v1/billing/plans)
  --dry-run      Print target configuration and exit 0
`);
  process.exit(0);
}

const baseUrl = (process.env.API_BASE_URL || "http://127.0.0.1:8080").replace(/\/+$/, "");
const connections = Math.max(1, Number(process.env.CONNECTIONS || 20));
const durationSec = Math.max(1, Number(process.env.DURATION || 10));
const pipelining = Math.max(1, Number(process.env.PIPELINING || 1));
const authToken = process.env.AUTH_TOKEN?.trim() || "";
const routes = (process.env.ROUTES || "/healthz,/readyz,/api/v1/billing/plans")
  .split(",")
  .map((s) => s.trim())
  .filter(Boolean);

if (authToken && !routes.includes("/api/v1/workspace/bootstrap")) {
  routes.push("/api/v1/workspace/bootstrap");
}

if (args.includes("--dry-run")) {
  console.log(JSON.stringify({ baseUrl, connections, durationSec, pipelining, routes, authConfigured: Boolean(authToken) }, null, 2));
  process.exit(0);
}

function canRunNpxAutocannon() {
  const probe = spawnSync("npx", ["--no-install", "autocannon", "--version"], { stdio: "ignore" });
  return probe.status === 0;
}

function runNpxAutocannon(url) {
  const cliArgs = [
    "--yes",
    "autocannon",
    "-c",
    String(connections),
    "-d",
    String(durationSec),
    "-p",
    String(pipelining),
    "-H",
    "Accept-Encoding=gzip",
  ];
  if (authToken) {
    cliArgs.push("-H", `Authorization=Bearer ${authToken}`);
  }
  cliArgs.push(url);

  const res = spawnSync("npx", cliArgs, { stdio: "inherit" });
  return res.status === 0;
}

function requestOnce(urlStr) {
  return new Promise((resolve) => {
    const parsed = new URL(urlStr);
    const mod = parsed.protocol === "https:" ? https : http;
    const startedAt = performance.now();
    const headers = { "Accept-Encoding": "gzip" };
    if (authToken) headers.Authorization = `Bearer ${authToken}`;

    const req = mod.request(parsed, { method: "GET", headers, timeout: 10_000 }, (res) => {
      let bytes = 0;
      res.on("data", (chunk) => {
        bytes += chunk.length;
      });
      res.on("end", () => {
        resolve({
          status: res.statusCode || 0,
          bytes,
          ms: performance.now() - startedAt,
          encoding: res.headers["content-encoding"] || "identity",
        });
      });
    });
    req.on("timeout", () => {
      req.destroy(new Error("timeout"));
    });
    req.on("error", () => {
      resolve({ status: 0, bytes: 0, ms: performance.now() - startedAt, encoding: "error" });
    });
    req.end();
  });
}

async function runNativeBenchmark(url) {
  const latencies = [];
  const deadline = performance.now() + durationSec * 1000;
  let okCount = 0;
  let errCount = 0;
  let totalBytes = 0;
  let gzipCount = 0;

  async function worker() {
    while (performance.now() < deadline) {
      const sample = await requestOnce(url);
      latencies.push(sample.ms);
      totalBytes += sample.bytes;
      if (sample.encoding.includes("gzip")) gzipCount += 1;
      if (sample.status >= 200 && sample.status < 400) okCount += 1;
      else errCount += 1;
    }
  }

  await Promise.all(Array.from({ length: connections }, () => worker()));
  latencies.sort((a, b) => a - b);
  const pct = (p) => {
    if (latencies.length === 0) return 0;
    const idx = Math.min(latencies.length - 1, Math.floor((p / 100) * latencies.length));
    return Number(latencies[idx].toFixed(2));
  };
  const rps = Number((latencies.length / durationSec).toFixed(1));
  console.log(
    JSON.stringify(
      {
        url,
        requests: latencies.length,
        ok: okCount,
        non2xxOrErr: errCount,
        rps,
        p50Ms: pct(50),
        p95Ms: pct(95),
        p99Ms: pct(99),
        totalKB: Number((totalBytes / 1024).toFixed(1)),
        gzipResponses: gzipCount,
      },
      null,
      2
    )
  );
  return errCount === 0 || okCount > 0;
}

const useAutocannon = canRunNpxAutocannon() || process.env.USE_NPX_AUTOCANNON === "1";
let allHealthy = true;

for (const route of routes) {
  const normalized = route.startsWith("/") ? route : `/${route}`;
  const target = `${baseUrl}${normalized}`;
  console.log(`\n=== Benchmarking ${target} (${connections} conns, ${durationSec}s) ===`);
  const ok = useAutocannon ? runNpxAutocannon(target) : await runNativeBenchmark(target);
  if (!ok) allHealthy = false;
}

if (!allHealthy) {
  process.exitCode = 1;
}
