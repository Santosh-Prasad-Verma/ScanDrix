#!/usr/bin/env node
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";

const args = process.argv.slice(2);
if (args.includes("--help") || args.includes("-h")) {
  console.log(`ScanDrix Lighthouse Mobile Runner

Environment / Options:
  LIGHTHOUSE_URL   Target URL (default: http://127.0.0.1:3001/sign-in)
  LIGHTHOUSE_OUT   Output directory (default: .lighthouse-reports)
  --dry-run        Print invocation command and exit 0
`);
  process.exit(0);
}

const targetUrl = args.find((a) => !a.startsWith("-")) || process.env.LIGHTHOUSE_URL || "http://127.0.0.1:3001/sign-in";
const outDir = path.resolve(process.env.LIGHTHOUSE_OUT || ".lighthouse-reports");

const cliArgs = [
  "--yes",
  "lighthouse",
  targetUrl,
  "--output=json",
  "--output=html",
  `--output-path=${path.join(outDir, "report")}`,
  "--form-factor=mobile",
  "--throttling.cpuSlowdownMultiplier=4",
  "--chrome-flags=--headless --no-sandbox",
];

if (args.includes("--dry-run")) {
  console.log("npx", cliArgs.join(" "));
  process.exit(0);
}

fs.mkdirSync(outDir, { recursive: true });
const run = spawnSync("npx", cliArgs, { stdio: "inherit" });
process.exit(run.status ?? 1);
