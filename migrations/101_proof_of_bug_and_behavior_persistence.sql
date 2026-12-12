-- migrations/101_proof_of_bug_and_behavior_persistence.sql
-- Persists two-phase Proof-of-Bug metadata on fix_commits and dedicated
-- Runtime Behavior & Caller Impact snapshots on pull_request_reviews.

BEGIN;

ALTER TABLE IF EXISTS fix_commits
    ADD COLUMN IF NOT EXISTS proof_of_bug_verified BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS proof_method TEXT NOT NULL DEFAULT '';

ALTER TABLE IF EXISTS pull_request_reviews
    ADD COLUMN IF NOT EXISTS behavior_analysis JSONB NOT NULL DEFAULT '{}'::jsonb;

COMMIT;
