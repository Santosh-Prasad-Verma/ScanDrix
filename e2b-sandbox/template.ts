import { Template, waitForPort } from 'e2b';

const shadowsocksVersion = '1.24.0';
const downloadUrl = `https://github.com/shadowsocks/shadowsocks-rust/releases/download/v${shadowsocksVersion}/shadowsocks-v${shadowsocksVersion}.x86_64-unknown-linux-gnu.tar.xz`;

// Transparent proxy: all outbound TCP traffic is routed through the Shadowsocks server
// so git fetch, curl, etc. automatically use the proxy without any extra configuration.
export const scandrixTemplate = Template()
    .fromBaseImage()
    .aptInstall(['iptables', 'git', 'ripgrep', 'ca-certificates', 'curl'])
    .runCmd([
        `wget -q "${downloadUrl}" -O /tmp/shadowsocks.tar.xz`,
        `wget -q "${downloadUrl}.sha256" -O /tmp/shadowsocks.tar.xz.sha256`,
        'expected_sha="$(awk \'{print $1}\' /tmp/shadowsocks.tar.xz.sha256)" && [ -n "$expected_sha" ] && printf \'%s  /tmp/shadowsocks.tar.xz\n\' "$expected_sha" | sha256sum -c -',
        'tar -xf /tmp/shadowsocks.tar.xz -C /tmp',
        'sudo mv /tmp/sslocal /usr/local/bin/',
        'rm -f /tmp/shadowsocks.tar.xz /tmp/shadowsocks.tar.xz.sha256',
    ])
    .copy('config.json', 'config.json')
    .copy('iptables-rules.sh', 'iptables-rules.sh', { mode: 0o755 })
    .setStartCmd(
        'sudo sslocal -c config.json --protocol redir -b 0.0.0.0:12345 --daemonize && sudo ./iptables-rules.sh',
        waitForPort(12345),
    );
