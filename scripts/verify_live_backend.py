#!/usr/bin/env python3
"""Non-destructive live verification + stepped load test for ScanDrix backend (stdlib only)."""
import argparse
import base64
import concurrent.futures
import datetime
import http.client
import json
import socket
import ssl
import sys
import time
import urllib.parse

SECURITY_HEADERS = (
    "content-security-policy",
    "strict-transport-security",
    "x-content-type-options",
    "x-frame-options",
    "referrer-policy",
    "permissions-policy",
)
LEAK_MARKERS = ("goroutine ", "panic:", "SQLSTATE", "/app/internal/", "/build/cmd/")


def tls_context():
    ctx = ssl.create_default_context()
    ctx.minimum_version = ssl.TLSVersion.TLSv1_2
    return ctx


def request(base_url, method, path, headers=None, body=None, timeout=15):
    u = urllib.parse.urlparse(base_url)
    cls = http.client.HTTPSConnection if u.scheme == "https" else http.client.HTTPConnection
    port = u.port or (443 if u.scheme == "https" else 80)
    conn = cls(u.hostname, port, timeout=timeout, context=tls_context()) if u.scheme == "https" else cls(u.hostname, port, timeout=timeout)
    t0 = time.perf_counter()
    try:
        conn.request(method, path, body=body, headers=headers or {})
        resp = conn.getresponse()
        data = resp.read()
        ms = (time.perf_counter() - t0) * 1000
        hdrs = {k.lower(): v for k, v in resp.getheaders()}
        return resp.status, hdrs, data.decode("utf-8", "replace"), ms
    finally:
        conn.close()


def check_tls(hostname, port=443):
    ctx = tls_context()
    with socket.create_connection((hostname, port), timeout=10) as sock:
        with ctx.wrap_socket(sock, server_hostname=hostname) as ssock:
            cert = ssock.getpeercert()
            exp = datetime.datetime.strptime(cert["notAfter"], "%b %d %H:%M:%S %Y %Z").replace(tzinfo=datetime.timezone.utc)
            days_left = (exp - datetime.datetime.now(datetime.timezone.utc)).days
            return ssock.version(), ssock.cipher()[0], days_left, exp.isoformat()


def forged_alg_none_jwt():
    b64 = lambda d: base64.urlsafe_b64encode(json.dumps(d).encode()).rstrip(b"=").decode()
    return f"{b64({'alg': 'none', 'typ': 'JWT'})}.{b64({'sub': 'admin', 'role': 'owner', 'exp': 4102444800})}."


def run_functional(base_url, fallback_url=None):
    results = []

    def rec(name, ok, detail):
        results.append((name, ok, detail))
        mark = "PASS" if ok else "FAIL"
        print(f"[{mark}] {name}: {detail}")

    u = urllib.parse.urlparse(base_url)
    if u.scheme == "https":
        ver, cipher, days, exp = check_tls(u.hostname, u.port or 443)
        rec("TLS certificate", days > 7 and ver in ("TLSv1.2", "TLSv1.3"), f"{ver} {cipher}, expires in {days}d ({exp})")

        # HTTP -> HTTPS check
        try:
            st, hdrs, _, ms = request(f"http://{u.hostname}", "GET", "/livez", timeout=8)
            loc = hdrs.get("location", "")
            rec("HTTP plaintext redirect", st in (301, 302, 307, 308) and loc.startswith("https://"), f"HTTP {st} location={loc!r}")
        except Exception as e:
            rec("HTTP plaintext redirect", False, f"error: {e}")

    # Core probes
    st, hdrs, body, ms = request(base_url, "GET", "/livez")
    rec("GET /livez", st == 200 and '"ok"' in body, f"HTTP {st} {ms:.0f}ms")

    missing = [h for h in SECURITY_HEADERS if h not in hdrs]
    rec("Security headers", not missing, "all present" if not missing else f"missing={missing}")

    st, _, body, ms = request(base_url, "GET", "/healthz")
    pg_up = False
    heap_mb = None
    pg_ms = None
    try:
        j = json.loads(body)
        pg = j.get("details", {}).get("database", {}).get("postgres", {})
        pg_up = pg.get("status") == "up"
        pg_ms = pg.get("latency_ms")
        hb = j.get("details", {}).get("application", {}).get("memory_heap_bytes")
        heap_mb = round(hb / (1024 * 1024), 2) if hb else None
    except Exception:
        pass
    rec("GET /healthz (DB + heap)", st == 200 and pg_up, f"HTTP {st} {ms:.0f}ms postgres_up={pg_up} pg_ms={pg_ms} heap_mb={heap_mb}")

    st, _, body, ms = request(base_url, "GET", "/readyz")
    rec("GET /readyz", st in (200, 404), f"HTTP {st} {ms:.0f}ms")

    # Public API & JWKS
    st, _, body, ms = request(base_url, "GET", "/.well-known/jwks.json")
    has_keys = False
    try:
        has_keys = bool(json.loads(body).get("keys"))
    except Exception:
        pass
    rec("GET /.well-known/jwks.json", st == 200 and has_keys, f"HTTP {st} {ms:.0f}ms has_keys={has_keys}")

    for path in ("/billing/plans", "/billing/trial-terms"):
        st, _, body, ms = request(base_url, "GET", path)
        leaked = any(m in body for m in LEAK_MARKERS)
        rec(f"GET {path}", st == 200 and not leaked, f"HTTP {st} {ms:.0f}ms bytes={len(body)}")

    # Root should not 500 or return rate limiter unavailable
    st, _, body, ms = request(base_url, "GET", "/")
    rec("GET / (no 503 rate-limit error)", st in (200, 404) and "rate limiter unavailable" not in body, f"HTTP {st} {ms:.0f}ms")

    # CORS check (evil origin must not get reflected with credentials)
    st, hdrs, _, ms = request(
        base_url, "OPTIONS", "/billing/plans",
        headers={"Origin": "https://evil.example.com", "Access-Control-Request-Method": "GET"},
    )
    acao = hdrs.get("access-control-allow-origin", "")
    acac = hdrs.get("access-control-allow-credentials", "").lower()
    cors_ok = not (acao == "https://evil.example.com" and acac == "true") and acao != "*"
    rec("CORS blocks untrusted origin", cors_ok, f"HTTP {st} ACAO={acao!r} ACAC={acac!r}")

    # Auth fail-closed + alg:none rejection
    bad_tok = forged_alg_none_jwt()
    for path in ("/capabilities", "/pull-requests", "/reports"):
        st1, _, b1, _ = request(base_url, "GET", path)
        st2, _, b2, _ = request(base_url, "GET", path, headers={"Authorization": f"Bearer {bad_tok}"})
        st3, _, b3, _ = request(base_url, "GET", path, headers={"Authorization": "Bearer invalid.token.here"})
        ok = st1 == 401 and st2 == 401 and st3 == 401 and not any(m in (b1 + b2 + b3) for m in LEAK_MARKERS)
        rec(f"Auth fail-closed {path}", ok, f"no_tok={st1} alg_none={st2} bad_tok={st3}")

    # Unsigned webhooks MUST reject (never 200 or 500)
    webhook_paths = (
        "/webhooks/github",
        "/webhooks/gitlab",
        "/webhooks/bitbucket",
        "/webhooks/forgejo",
        "/webhooks/razorpay",
        "/webhooks/stripe",
        "/webhooks/jira",
        "/webhooks/linear",
        "/webhooks/qstash",
        "/webhooks/cloudflare-workflow",
    )
    payload = json.dumps({"zen": "smoke-test", "id": "0"})
    for path in webhook_paths:
        st, _, body, ms = request(base_url, "POST", path, headers={"Content-Type": "application/json"}, body=payload)
        leaked = any(m in body for m in LEAK_MARKERS)
        rec(f"Unsigned POST {path}", st in (400, 401, 403, 404, 405, 503) and not leaked, f"HTTP {st} {ms:.0f}ms")

    # Malformed JSON & SQLi-like query robustness
    st, _, body, _ = request(base_url, "POST", "/webhooks/github", headers={"Content-Type": "application/json"}, body="{bad json")
    rec("Malformed JSON rejected safely", st < 500 and not any(m in body for m in LEAK_MARKERS), f"HTTP {st}")

    st, _, body, _ = request(base_url, "GET", "/billing/plans?id=1'%20OR%20'1'='1")
    rec("SQLi probe safe", st < 500 and not any(m in body for m in LEAK_MARKERS), f"HTTP {st}")

    st, _, body, _ = request(base_url, "GET", "/../../../etc/passwd")
    rec("Path traversal safe", st in (400, 403, 404) and "root:x:" not in body, f"HTTP {st}")

    if fallback_url:
        st, _, body, ms = request(fallback_url, "GET", "/livez")
        rec(f"Default endpoint {fallback_url}", st == 200, f"HTTP {st} {ms:.0f}ms")

    passed = sum(1 for _, ok, _ in results if ok)
    print(f"\nFUNCTIONAL SUMMARY: {passed}/{len(results)} passed")
    return passed, len(results)


def percentile(sorted_vals, pct):
    if not sorted_vals:
        return 0.0
    idx = min(len(sorted_vals) - 1, max(0, int(round((pct / 100) * (len(sorted_vals) - 1)))))
    return sorted_vals[idx]


def load_stage(base_url, path, total_requests, concurrency, timeout=15):
    u = urllib.parse.urlparse(base_url)
    use_https = u.scheme == "https"
    host = u.hostname
    port = u.port or (443 if use_https else 80)
    per_worker = [total_requests // concurrency + (1 if i < total_requests % concurrency else 0) for i in range(concurrency)]

    def worker(n):
        statuses = {}
        lats = []
        errs = 0
        conn = None
        ctx = tls_context() if use_https else None
        try:
            for _ in range(n):
                t0 = time.perf_counter()
                try:
                    if conn is None:
                        conn = http.client.HTTPSConnection(host, port, timeout=timeout, context=ctx) if use_https else http.client.HTTPConnection(host, port, timeout=timeout)
                    conn.request("GET", path, headers={"Connection": "keep-alive"})
                    resp = conn.getresponse()
                    resp.read()
                    ms = (time.perf_counter() - t0) * 1000
                    statuses[resp.status] = statuses.get(resp.status, 0) + 1
                    lats.append(ms)
                except Exception:
                    errs += 1
                    try:
                        if conn:
                            conn.close()
                    except Exception:
                        pass
                    conn = None
        finally:
            try:
                if conn:
                    conn.close()
            except Exception:
                pass
        return statuses, lats, errs

    t_start = time.perf_counter()
    agg_status = {}
    agg_lats = []
    agg_errs = 0
    with concurrent.futures.ThreadPoolExecutor(max_workers=concurrency) as ex:
        for st_map, lats, errs in ex.map(worker, per_worker):
            for k, v in st_map.items():
                agg_status[k] = agg_status.get(k, 0) + v
            agg_lats.extend(lats)
            agg_errs += errs
    elapsed = time.perf_counter() - t_start
    agg_lats.sort()
    ok_200 = agg_status.get(200, 0)
    rps_all = (len(agg_lats) + agg_errs) / elapsed if elapsed > 0 else 0
    rps_200 = ok_200 / elapsed if elapsed > 0 else 0
    row = {
        "path": path,
        "reqs": total_requests,
        "conc": concurrency,
        "elapsed_s": round(elapsed, 2),
        "rps_total": round(rps_all, 1),
        "rps_200": round(rps_200, 1),
        "p50_ms": round(percentile(agg_lats, 50), 1),
        "p95_ms": round(percentile(agg_lats, 95), 1),
        "p99_ms": round(percentile(agg_lats, 99), 1),
        "max_ms": round(agg_lats[-1], 1) if agg_lats else 0.0,
        "statuses": agg_status,
        "net_errs": agg_errs,
    }
    print(
        f"{path:24s} c={concurrency:<3d} n={total_requests:<4d} "
        f"rps={row['rps_total']:6.1f} (200={row['rps_200']:5.1f}) "
        f"p50={row['p50_ms']:6.1f}ms p95={row['p95_ms']:6.1f}ms p99={row['p99_ms']:6.1f}ms "
        f"max={row['max_ms']:6.1f}ms status={agg_status} errs={agg_errs}"
    )
    return row


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base-url", required=True)
    ap.add_argument("--fallback-url", default="")
    ap.add_argument("--skip-load", action="store_true")
    args = ap.parse_args()

    base = args.base_url.rstrip("/")
    passed, total = run_functional(base, args.fallback_url.rstrip("/") or None)

    if not args.skip_load:
        print("\n=== STEPPED LOAD TEST (keep-alive, non-destructive GETs) ===")
        stages = [
            ("/livez", 20, 1),
            ("/livez", 100, 10),
            ("/livez", 200, 25),
            ("/livez", 300, 50),
            ("/livez", 400, 100),
            ("/billing/plans", 50, 5),
            ("/billing/plans", 100, 15),
            ("/healthz", 10, 1),
            ("/healthz", 30, 5),
            ("/healthz", 50, 10),
            ("/healthz", 60, 20),
        ]
        for path, n, c in stages:
            row = load_stage(base, path, n, c)
            # Stop escalating this path if >20% network/5xx errors to avoid harming live Free tier
            bad_5xx = sum(v for k, v in row["statuses"].items() if k >= 500)
            if (row["net_errs"] + bad_5xx) > 0.2 * n:
                print(f"  [STOP] high 5xx/error rate on {path} at c={c}")
                break

    sys.exit(0 if passed == total else 1)


if __name__ == "__main__":
    main()
