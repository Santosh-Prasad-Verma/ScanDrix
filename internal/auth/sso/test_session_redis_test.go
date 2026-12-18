package sso_test

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/auth/sso"
)

func TestSSOTestSessionWorkbench_PersistsAcrossReplicasViaRedis(t *testing.T) {
	mr := miniredis.RunT(t)
	rdbA := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdbA.Close() }()
	rdbB := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdbB.Close() }()

	wbPodA := sso.NewSSOTestSessionWorkbench(nil, nil)
	wbPodA.AttachRedis(rdbA)

	wbPodB := sso.NewSSOTestSessionWorkbench(nil, nil)
	wbPodB.AttachRedis(rdbB)

	wsID := uuid.New()
	ctx := context.Background()
	sess, err := wbPodA.CreateSessionWithConfig(
		ctx,
		wsID,
		sso.ProviderTypeOIDC,
		"https://idp.example.com",
		[]string{"acme.com"},
		"owner@acme.com",
		sso.SSOTestConfig{OIDCIssuer: "https://idp.example.com", ClientID: "cid", ClientSecret: "super-secret"},
	)
	if err != nil {
		t.Fatalf("CreateSessionWithConfig failed: %v", err)
	}

	got, err := wbPodB.GetSession(ctx, sess.SessionID)
	if err != nil {
		t.Fatalf("expected Pod B to load SSO test session from Redis, got %v", err)
	}
	if got.SessionID != sess.SessionID || got.WorkspaceID != wsID || got.PKCEChallenge == "" {
		t.Fatalf("unexpected restored session from Pod B: %+v", got)
	}
}
