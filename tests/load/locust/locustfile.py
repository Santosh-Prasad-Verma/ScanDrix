# tests/load/locust/locustfile.py
# Locust user-journey load test for the LOCAL ScanDrix stack. Complements the k6
# arrival-rate scenarios in tests/load/k6/scenarios.js with realistic mixed
# journeys (browse, authenticate, ingest webhooks, billing webhook).
#
#   locust -f tests/load/locust/locustfile.py --host http://localhost:8080 \
#          --headless -u 1000 -r 200 -t 2m --csv tests/load/results/locust
#
# Step the stages with: -u 1000, 5000, 10000, 20000, 50000 (use --processes N or
# distributed workers: --master / --worker for the higher stages).
#
# Secrets come from the environment only; nothing is hardcoded or printed.
import hashlib
import hmac
import json
import os
import time
import uuid

from locust import HttpUser, between, events, task

API_HOST_ALLOWED = [h.strip() for h in os.getenv("ALLOWED_HOSTS", "localhost,127.0.0.1").split(",")]
WEBHOOKS_BASE = os.getenv("WEBHOOKS_BASE_URL", "http://localhost:8081")
GITHUB_SECRET = os.getenv("GITHUB_WEBHOOK_SECRET", "")
BILLING_SECRET = os.getenv("RAZORPAY_WEBHOOK_SECRET", "")


@events.init.add_listener
def _guard(environment, **_kwargs):
    host = (environment.host or "").replace("https://", "").replace("http://", "").split(":")[0].split("/")[0]
    if host not in API_HOST_ALLOWED:
        raise SystemExit(f"Refusing to load-test non-allowed host: {host} (set ALLOWED_HOSTS to override)")
    if not GITHUB_SECRET or not BILLING_SECRET:
        raise SystemExit("GITHUB_WEBHOOK_SECRET and RAZORPAY_WEBHOOK_SECRET must be set in the environment")


def _sig(secret: str, body: str) -> str:
    return hmac.new(secret.encode(), body.encode(), hashlib.sha256).hexdigest()


class ScanDrixUser(HttpUser):
    wait_time = between(0.05, 0.3)

    def on_start(self):
        nonce = uuid.uuid4().hex[:12]
        self.email = f"locust.{nonce}@scandrix.internal"
        self.password = f"Loc-{nonce}-Zq7!x"
        self.token = None
        # Register each virtual user once (bounded: one welcome email per user).
        with self.client.post(
            "/api/v1/auth/register",
            json={"email": self.email, "password": self.password, "workspace_name": f"loc-{nonce}"},
            name="POST /auth/register (setup)",
            catch_response=True,
        ) as res:
            if res.status_code == 201 and "accessToken" in res.text:
                self.token = res.json()["accessToken"]
                res.success()
            elif res.status_code == 429:
                res.success()  # limiter answered: not a capacity failure
            else:
                res.failure(f"register failed: {res.status_code}")

    def _auth(self):
        return {"Authorization": f"Bearer {self.token}"} if self.token else {}

    @task(8)
    def health(self):
        self.client.get("/livez", name="GET /livez")

    @task(4)
    def plans(self):
        self.client.get("/api/v1/billing/plans", name="GET /billing/plans")

    @task(6)
    def me(self):
        if self.token:
            self.client.get("/api/v1/auth/me", headers=self._auth(), name="GET /auth/me")

    @task(4)
    def teams(self):
        if self.token:
            self.client.get("/api/v1/teams", headers=self._auth(), name="GET /teams")

    @task(2)
    def login(self):
        self.client.post(
            "/api/v1/auth/login",
            json={"email": self.email, "password": self.password},
            name="POST /auth/login",
        )

    @task(5)
    def github_webhook(self):
        pr = int(time.time() * 1000) % 1_000_000
        body = json.dumps({
            "action": "opened",
            "number": pr,
            "pull_request": {"id": pr, "number": pr, "title": f"locust {pr}",
                             "head": {"sha": f"sha-head-{pr}"}, "base": {"sha": "sha-base-0"},
                             "user": {"login": "locust-user"}},
            "repository": {"id": 990182, "full_name": "scandrix/load-repo"},
        })
        self.client.post(
            f"{WEBHOOKS_BASE}/webhooks/github",
            data=body,
            headers={
                "Content-Type": "application/json",
                "X-GitHub-Event": "pull_request",
                "X-GitHub-Delivery": str(uuid.uuid4()),
                "X-Hub-Signature-256": "sha256=" + _sig(GITHUB_SECRET, body),
            },
            name="POST /webhooks/github",
        )

    @task(3)
    def billing_webhook(self):
        body = json.dumps({
            "event": "subscription.charged",
            "payload": {"payment": {"entity": {"id": f"pay_loc_{uuid.uuid4().hex[:10]}",
                                               "amount": 49900, "currency": "USD", "status": "captured"}}},
        })
        self.client.post(
            "/api/v1/webhooks/billing/webhook",
            data=body,
            headers={
                "Content-Type": "application/json",
                "X-Razorpay-Signature": _sig(BILLING_SECRET, body),
                "X-Razorpay-Event-Id": f"evt_loc_{uuid.uuid4().hex[:12]}",
            },
            name="POST /webhooks/billing/webhook",
        )
