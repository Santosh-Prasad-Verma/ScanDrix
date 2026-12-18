package chatops

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
)

func TestChatOpsStore_LiveNeonRoundtripAndRLS(t *testing.T) {
	dsn := os.Getenv("SCANDRIX_E2E_RUNTIME_DSN")
	if dsn == "" {
		t.Skip("set SCANDRIX_E2E_RUNTIME_DSN to test ChatOps persistence against live Neon")
	}
	ctx := context.Background()
	client, err := database.NewClient(ctx, dsn)
	if err != nil {
		t.Fatalf("connect neon: %v", err)
	}
	defer client.Close()

	wsA, wsB, userA := uuid.New(), uuid.New(), uuid.New()
	defer func() {
		_ = client.ExecAsSystem(context.Background(), func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM public.workspaces WHERE id IN ($1, $2)`, wsA, wsB)
			return nil
		})
	}()
	if err := client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		for _, ws := range []uuid.UUID{wsA, wsB} {
			if _, err := tx.Exec(ctx, `INSERT INTO public.workspaces (id, name, slug) VALUES ($1, $2, $2)`, ws, "chat-"+ws.String()[:8]); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed workspaces: %v", err)
	}

	store := NewPostgresStore(client)
	if _, err := store.UpsertChannelApproval(ctx, ChannelApproval{
		WorkspaceID:        wsA,
		Provider:           ProviderDiscord,
		TeamOrGuildID:      "guild-1",
		ChannelID:          "chan-1",
		AllowPublicChannel: true,
		ApprovedByUserID:   userA,
	}); err != nil {
		t.Fatalf("UpsertChannelApproval: %v", err)
	}
	allowed, err := store.IsChannelApproved(ctx, wsA, ProviderDiscord, "guild-1", "chan-1")
	if err != nil || !allowed {
		t.Fatalf("expected channel approved in wsA, got allowed=%v err=%v", allowed, err)
	}
	allowedB, _ := store.IsChannelApproved(ctx, wsB, ProviderDiscord, "guild-1", "chan-1")
	if allowedB {
		t.Fatalf("RLS leak: wsB read wsA channel approval")
	}

	sk, err := store.UpsertSkill(ctx, SkillArtifact{
		WorkspaceID:     wsA,
		Slug:            "safe-sql",
		Name:            "Safe SQL",
		VisibilityScope: "private",
		SkillMarkdown:   "# Safe SQL\nUse parameterized queries.",
		AuthorUserID:    userA,
	})
	if err != nil || !VerifySkillDigest("# Safe SQL\nUse parameterized queries.", sk.SHA256Digest) {
		t.Fatalf("UpsertSkill / VerifySkillDigest failed: %v", err)
	}
	pubSkills, _ := store.ListSkills(ctx, wsA, true)
	if len(pubSkills) != 0 {
		t.Fatalf("expected private skill excluded from public visibility query")
	}
}
