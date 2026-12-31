import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { Template } from 'e2b';

// Hardened non-sudo E2B Pro templates (zero Shadowsocks, uid=10001, SUID-stripped, offline scanners).
// Mirrors docker/sandbox.Dockerfile (VM-A) and docker/test-vm.Dockerfile (VM-B) using Build System 2.0
// because E2B's Dockerfile parser does not support multi-stage COPY --from= builds.
//
// VM-A: scandrix-static-vm (1.5 GiB / 2 vCPU) — static analyzers & read-only agent verification
// VM-B: scandrix-test-vm   (4.0 GiB / 4 vCPU) — isolated PR compilation, test, & exploit verification

const DOCKER_CONTEXT_DIR = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../docker');
const GO_VERSION = '1.26.0';
const GO_LINUX_AMD64_SHA256 = 'aac1b08a0fb0c4e0a7c1555beb7b59180b05dfc5a3d62e40e9de90cd42f88235';
const GITLEAKS_VERSION = 'v8.30.1';
const SEMGREP_VERSION = '1.190.0';
const RUFF_VERSION = '0.16.4';
const AST_GREP_VERSION = '0.51.4';
const TYPESCRIPT_VERSION = '5.9.3';
const ESLINT_VERSION = '9.39.5';

const installVerifiedGoCmd = [
    `curl -fsSL https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz -o /tmp/go.tgz`,
    `echo "${GO_LINUX_AMD64_SHA256}  /tmp/go.tgz" | sha256sum -c -`,
    'rm -rf /usr/local/go',
    'tar -C /usr/local -xzf /tmp/go.tgz',
    'rm -f /tmp/go.tgz',
].join(' && ');

const installVerifiedNodeCmd = [
    'install -d -m 0755 /etc/apt/keyrings',
    'curl -fsSL https://deb.nodesource.com/gpgkey/nodesource-repo.gpg.key | gpg --dearmor -o /etc/apt/keyrings/nodesource.gpg',
    'chmod a+r /etc/apt/keyrings/nodesource.gpg',
    'echo "deb [signed-by=/etc/apt/keyrings/nodesource.gpg] https://deb.nodesource.com/node_22.x nodistro main" > /etc/apt/sources.list.d/nodesource.list',
    'apt-get update',
    'apt-get install -y --no-install-recommends nodejs',
    'rm -rf /var/lib/apt/lists/*',
].join(' && ');

const commonHardeningCmds = [
    // Purge sudo and strip SUID/SGID bits cleanly while running build steps as root.
    'apt-get purge -y sudo 2>/dev/null || true',
    'groupadd -f -g 10001 scandrix && (id -u scandrix >/dev/null 2>&1 || useradd -m -u 10001 -g scandrix -s /bin/sh scandrix)',
    'mkdir -p /workspace /opt/scandrix/rules /tmp && chown -R scandrix:scandrix /workspace /opt/scandrix && chmod 1777 /tmp',
    'find /bin /usr/bin /sbin /usr/sbin -perm /6000 -exec chmod a-s {} + 2>/dev/null || true',
];

const commonRuntimeVerifyCmds = [
    '[ "$(id -u)" = "10001" ]',
    '! command -v sudo >/dev/null 2>&1',
    'ulimit -f 262144 && [ "$(ulimit -f)" = "262144" ]',
    'PROBE="/tmp/sdrx-exec-probe-$$" && printf "#!/bin/sh\\nexit 0\\n" > "$PROBE" && chmod +x "$PROBE" && "$PROBE" && rm -f "$PROBE"',
];

function createHardenedTemplateBuilder() {
    return Template({
        fileContextPath: DOCKER_CONTEXT_DIR,
        fileIgnorePatterns: ['.env', '.env.*', '*.pem', '*.key'],
    });
}

export const scandrixStaticVmTemplate = createHardenedTemplateBuilder()
    .fromImage('python:3.12-slim-bookworm')
    .aptInstall(['ca-certificates', 'curl', 'git', 'ripgrep', 'gnupg'])
    .runCmd([
        installVerifiedGoCmd,
        `GOTOOLCHAIN=local /usr/local/go/bin/go install github.com/zricethezav/gitleaks/v8@${GITLEAKS_VERSION} && cp /root/go/bin/gitleaks /usr/local/bin/gitleaks && rm -rf /root/go`,
        installVerifiedNodeCmd,
        `pip install --no-cache-dir semgrep==${SEMGREP_VERSION} ruff==${RUFF_VERSION} ast-grep-cli==${AST_GREP_VERSION} && npm install -g --no-audit --no-fund typescript@${TYPESCRIPT_VERSION} eslint@${ESLINT_VERSION}`,
        ...commonHardeningCmds,
    ])
    .copy('scripts/scandrix-unpack', '/usr/local/bin/scandrix-unpack', { mode: 0o755 })
    .copy('rules', '/opt/scandrix/rules', { user: 'scandrix' })
    .setEnvs({
        PATH: '/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin',
        HOME: '/tmp',
        TMPDIR: '/tmp',
        GOTOOLCHAIN: 'local',
        SEMGREP_SEND_METRICS: 'off',
        SEMGREP_ENABLE_VERSION_CHECK: '0',
        NPM_CONFIG_UPDATE_NOTIFIER: 'false',
    })
    .setWorkdir('/workspace')
    .setUser('scandrix')
    .runCmd([
        ...commonRuntimeVerifyCmds,
        'command -v semgrep && command -v ast-grep && command -v gitleaks && command -v scandrix-unpack && command -v go && command -v ruff && command -v eslint && command -v tsc',
        'test -f /opt/scandrix/rules/semgrep.yml && test -f /opt/scandrix/rules/sgconfig.yml && test -f /opt/scandrix/rules/gitleaks.toml',
        'semgrep scan --validate --metrics=off --disable-version-check --config=/opt/scandrix/rules/semgrep.yml',
        'ast-grep scan --config=/opt/scandrix/rules/sgconfig.yml --json=compact /opt/scandrix/rules >/dev/null',
        'gitleaks detect --no-git --config=/opt/scandrix/rules/gitleaks.toml --report-format json --report-path /dev/null /opt/scandrix/rules >/dev/null',
    ]);

export const scandrixTestVmTemplate = createHardenedTemplateBuilder()
    .fromImage('python:3.12-slim-bookworm')
    .aptInstall(['ca-certificates', 'curl', 'git', 'ripgrep', 'gnupg', 'build-essential', 'ffmpeg', 'xvfb'])
    .runCmd([
        installVerifiedGoCmd,
        installVerifiedNodeCmd,
        'mkdir -p /opt/scandrix-verify && cd /opt/scandrix-verify && npm init -y && npm install --no-audit --no-fund playwright@1.52.0 && npx playwright install-deps chromium && npx playwright install chromium && chmod -R a+rX /opt/scandrix-verify',
        ...commonHardeningCmds,
    ])
    .copy('scripts/scandrix-unpack', '/usr/local/bin/scandrix-unpack', { mode: 0o755 })
    .setEnvs({
        PATH: '/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin',
        HOME: '/tmp',
        TMPDIR: '/tmp',
        GOTOOLCHAIN: 'local',
        NPM_CONFIG_UPDATE_NOTIFIER: 'false',
    })
    .setWorkdir('/workspace')
    .setUser('scandrix')
    .runCmd([
        ...commonRuntimeVerifyCmds,
        'command -v go && command -v node && command -v python3 && command -v scandrix-unpack',
        'go version && node -v',
    ]);

// Backwards-compatible default export points to the hardened static analysis template.
export const scandrixTemplate = scandrixStaticVmTemplate;
