# tests/benchmarks/locust_100k_users.py
# Locust Load Test Suite for ScanDrix 100k-User Multi-Tenant Traffic & Rebase Storm Simulation

import hmac
import hashlib
import json
import os
import time
import uuid
from locust import HttpUser, task, between, events

class ScanDrixEnterpriseUser(HttpUser):
    wait_time = between(0.1, 0.5)

    def on_start(self):
        self.tenant_id = str(uuid.uuid4())
        self.user_id = str(uuid.uuid4())
        self.secret = os.getenv("GITHUB_WEBHOOK_SECRET") or os.getenv("WEBHOOK_SECRET")
        if not self.secret:
            raise ValueError("GITHUB_WEBHOOK_SECRET must be set in .env (Master Rule 1.1)")
        self.repo = f"enterprise-{self.tenant_id[:8]}/core-app"

    @task(5)
    def webhook_pr_opened(self):
        pr_number = int(time.time() * 1000) % 500000
        payload = {
            "action": "opened",
            "pull_request": {
                "id": pr_number,
                "number": pr_number,
                "title": f"Feature update for tenant {self.tenant_id[:6]}",
                "head": {"sha": f"sha-v1-{pr_number}"},
                "base": {"sha": "sha-main-base"},
                "user": {"login": f"user-{self.user_id[:8]}"}
            },
            "repository": {
                "full_name": self.repo
            }
        }
        data = json.dumps(payload)
        sig = "sha256=" + hmac.new(self.secret.encode(), data.encode(), hashlib.sha256).hexdigest()

        headers = {
            "Content-Type": "application/json",
            "X-GitHub-Event": "pull_request",
            "X-GitHub-Delivery": str(uuid.uuid4()),
            "X-Hub-Signature-256": sig,
        }
        self.client.post("/webhooks/github", data=data, headers=headers, name="/webhooks/github [opened]")

    @task(3)
    def rebase_storm_synchronize(self):
        pr_number = 42
        # Rapid series of 3 synchronize events representing rebase pushes
        for version in range(2, 5):
            payload = {
                "action": "synchronize",
                "pull_request": {
                    "id": pr_number,
                    "number": pr_number,
                    "title": "PR experiencing rapid rebases",
                    "head": {"sha": f"sha-rebase-v{version}-{pr_number}"},
                    "base": {"sha": "sha-main-base"},
                    "user": {"login": f"user-{self.user_id[:8]}"}
                },
                "repository": {
                    "full_name": self.repo
                }
            }
            data = json.dumps(payload)
            sig = "sha256=" + hmac.new(self.secret.encode(), data.encode(), hashlib.sha256).hexdigest()

            headers = {
                "Content-Type": "application/json",
                "X-GitHub-Event": "pull_request",
                "X-GitHub-Delivery": str(uuid.uuid4()),
                "X-Hub-Signature-256": sig,
            }
            self.client.post("/webhooks/github", data=data, headers=headers, name="/webhooks/github [rebase_sync]")
            time.sleep(0.01)

    @task(2)
    def poll_health(self):
        self.client.get("/health", name="/health")
