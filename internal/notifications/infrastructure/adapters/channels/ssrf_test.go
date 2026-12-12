package channels_test

import (
	"context"
	"net"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/notifications/domain/catalog"
	"github.com/scandrix/backend/internal/notifications/domain/contracts"
	"github.com/scandrix/backend/internal/notifications/domain/enums"
	"github.com/scandrix/backend/internal/notifications/infrastructure/adapters/channels"
)

func TestNotificationChannelAdaptersBlockSSRF(t *testing.T) {
	// Open a local listener and confirm zero TCP connections are dialed.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	var dialedCount atomic.Int32
	go func() {
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			dialedCount.Add(1)
			_ = c.Close()
		}
	}()

	loopbackURL := "http://" + ln.Addr().String() + "/hook"
	blockedTargets := []string{
		loopbackURL,
		"http://169.254.169.254/latest/meta-data/",
		"https://169.254.169.254/latest/meta-data/",
		"https://10.0.0.5/internal-hook",
		"https://192.168.1.25/hook",
		"http://hooks.example.com/plaintext",
	}

	webhookAdapter := channels.NewWebhookChannelAdapter("", "secret")
	slackAdapter := channels.NewSlackChannelAdapter("")
	discordAdapter := channels.NewDiscordChannelAdapter("")
	teamsAdapter := channels.NewTeamsChannelAdapter("")

	for _, target := range blockedTargets {
		baseCtx := contracts.DeliveryContext{
			DeliveryID:     uuid.NewString(),
			OrganizationID: uuid.NewString(),
			Event:          catalog.EventReviewFailed,
			Criticality:    enums.CriticalityCritical,
			Title:          "Test",
			Body:           "Test",
			Metadata: map[string]any{
				"webhookUrl":        target,
				"slackWebhookUrl":   target,
				"discordWebhookUrl": target,
				"teamsWebhookUrl":   target,
			},
		}

		if err := webhookAdapter.Deliver(context.Background(), baseCtx); err == nil {
			t.Errorf("WebhookChannelAdapter unexpectedly allowed SSRF target %q", target)
		}
		if err := slackAdapter.Deliver(context.Background(), baseCtx); err == nil {
			t.Errorf("SlackChannelAdapter unexpectedly allowed SSRF target %q", target)
		}
		if err := discordAdapter.Deliver(context.Background(), baseCtx); err == nil {
			t.Errorf("DiscordChannelAdapter unexpectedly allowed SSRF target %q", target)
		}
		if err := teamsAdapter.Deliver(context.Background(), baseCtx); err == nil {
			t.Errorf("TeamsChannelAdapter unexpectedly allowed SSRF target %q", target)
		}
	}

	if dialedCount.Load() != 0 {
		t.Fatalf("SSRF guard dialed loopback listener %d times; expected 0 dials", dialedCount.Load())
	}
}
