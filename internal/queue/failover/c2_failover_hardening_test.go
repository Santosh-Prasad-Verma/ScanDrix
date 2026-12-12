package failover

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseSQSReceiveResponse_PropagatesUnmarshalErrors(t *testing.T) {
	if _, err := ParseSQSReceiveResponse([]byte("<ReceiveMessageResponse><broken")); err == nil {
		t.Fatal("expected error for malformed SQS XML response")
	}
	if _, err := ParseSQSReceiveResponse([]byte("{invalid json")); err == nil {
		t.Fatal("expected error for malformed SQS JSON response")
	}
	msgs, err := ParseSQSReceiveResponse([]byte("   "))
	if err != nil || len(msgs) != 0 {
		t.Fatalf("expected nil, nil on whitespace body, got msgs=%v err=%v", msgs, err)
	}
}

func TestSQSProvider_HonorsDelayForStandardAndFIFOQueues(t *testing.T) {
	var mu sync.Mutex
	var forms []url.Values

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		f, _ := url.ParseQuery(string(raw))
		mu.Lock()
		forms = append(forms, f)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<SendMessageResponse><SendMessageResult><MessageId>m1</MessageId></SendMessageResult></SendMessageResponse>`))
	}))
	defer srv.Close()

	// Standard SQS should set DelaySeconds clamped to 900.
	stdProv := NewSQSProvider(SQSConfig{
		QueueURL:        srv.URL + "/000000000000/scandrix-standard",
		Region:          "us-east-1",
		AccessKeyID:     "AKIA",
		SecretAccessKey: "SEC",
	})
	env := Wrap("scandrix.reviews.v1", "", "scandrix.reviews.v1", 5, "ws-1", 1250, []byte(`{"raw":true}`))
	if err := stdProv.Publish(context.Background(), env); err != nil {
		t.Fatalf("standard Publish failed: %v", err)
	}

	envOver := Wrap("scandrix.reviews.v1", "", "scandrix.reviews.v1", 5, "ws-1", 9_999_000, []byte(`{"raw":true}`))
	if err := stdProv.Publish(context.Background(), envOver); err != nil {
		t.Fatalf("standard Publish over max failed: %v", err)
	}

	// FIFO SQS must omit DelaySeconds param and preserve RequestedDelaySeconds attribute.
	fifoProv := NewSQSProvider(SQSConfig{
		QueueURL:        srv.URL + "/000000000000/scandrix-jobs.fifo",
		Region:          "us-east-1",
		AccessKeyID:     "AKIA",
		SecretAccessKey: "SEC",
	})
	if err := fifoProv.Publish(context.Background(), env); err != nil {
		t.Fatalf("fifo Publish failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if got := forms[0].Get("DelaySeconds"); got != "2" {
		t.Fatalf("expected rounded DelaySeconds=2 on standard queue, got %q", got)
	}
	if got := forms[1].Get("DelaySeconds"); got != "900" {
		t.Fatalf("expected clamped DelaySeconds=900, got %q", got)
	}
	if forms[2].Get("DelaySeconds") != "" {
		t.Fatalf("FIFO SQS must not set per-message DelaySeconds param, got %q", forms[2].Get("DelaySeconds"))
	}
	foundAttr := false
	for i := 1; i <= 10; i++ {
		if forms[2].Get("MessageAttribute."+string(rune('0'+i))+".Name") == "RequestedDelaySeconds" &&
			forms[2].Get("MessageAttribute."+string(rune('0'+i))+".Value.StringValue") == "2" {
			foundAttr = true
		}
	}
	if !foundAttr {
		t.Fatalf("expected RequestedDelaySeconds=2 attribute on FIFO send, form=%v", forms[2])
	}
}

func TestSQSPoller_HandlesNonEnvelopePayloadsConcurrencyAndVisibilityHeartbeat(t *testing.T) {
	var visExtensions atomic.Int32
	var activeHandlers atomic.Int32
	var maxConcurrent atomic.Int32
	var served atomic.Bool
	var deletedMu sync.Mutex
	var deleted []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		f, _ := url.ParseQuery(string(raw))
		switch f.Get("Action") {
		case "ReceiveMessage":
			w.Header().Set("Content-Type", "text/xml")
			if served.CompareAndSwap(false, true) {
				_, _ = w.Write([]byte(`<ReceiveMessageResponse><ReceiveMessageResult>
					<Message><MessageId>raw-1</MessageId><ReceiptHandle>rcpt-raw-1</ReceiptHandle><Body>{"raw_event":"github_push"}</Body></Message>
					<Message><MessageId>raw-2</MessageId><ReceiptHandle>rcpt-raw-2</ReceiptHandle><Body>{"raw_event":"gitlab_mr"}</Body></Message>
				</ReceiveMessageResult></ReceiveMessageResponse>`))
				return
			}
			_, _ = w.Write([]byte(`<ReceiveMessageResponse><ReceiveMessageResult></ReceiveMessageResult></ReceiveMessageResponse>`))
		case "ChangeMessageVisibility":
			visExtensions.Add(1)
			w.WriteHeader(http.StatusOK)
		case "DeleteMessage":
			deletedMu.Lock()
			deleted = append(deleted, f.Get("ReceiptHandle"))
			deletedMu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "unknown", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	client := NewSQSClient("", "us-east-1", "AKIA", "SEC", srv.Client())
	queueURL := srv.URL + "/000000000000/scandrix-standard"

	var handledCount atomic.Int32
	poller := NewSQSPoller(client, queueURL, "scandrix.reviews.v1", func(_ context.Context, env Envelope) error {
		cur := activeHandlers.Add(1)
		for {
			prev := maxConcurrent.Load()
			if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(85 * time.Millisecond)
		activeHandlers.Add(-1)
		if !strings.Contains(string(env.Payload), "raw_event") {
			t.Errorf("expected raw payload forwarded, got %s", string(env.Payload))
		}
		handledCount.Add(1)
		return nil
	}, nil)
	poller.pollInterval = 15 * time.Millisecond
	poller.heartbeatInterval = 25 * time.Millisecond
	poller.maxConcurrency = 2

	ctx, cancel := context.WithCancel(context.Background())
	poller.Start(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		deletedMu.Lock()
		n := len(deleted)
		deletedMu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	poller.Stop()

	if handledCount.Load() != 2 {
		t.Fatalf("expected 2 non-envelope SQS payloads handled, got %d", handledCount.Load())
	}
	if maxConcurrent.Load() < 2 {
		t.Fatalf("expected concurrent SQS batch processing (>=2), got max=%d", maxConcurrent.Load())
	}
	if visExtensions.Load() == 0 {
		t.Fatal("expected ChangeMessageVisibility heartbeat to fire during slow handler")
	}
}

func TestCloudflareProviderAndPoller_NonEnvelopeDelayAndLeaseHeartbeat(t *testing.T) {
	var sentDelay float64
	var pulledOnce atomic.Bool
	var acked []string
	var leaseExtends atomic.Int32
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/messages"):
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			if d, ok := body["delay_seconds"].(float64); ok {
				sentDelay = d
			}
			_, _ = w.Write([]byte(`{"success":true}`))
		case strings.HasSuffix(r.URL.Path, "/messages/pull"):
			if pulledOnce.CompareAndSwap(false, true) {
				_, _ = w.Write([]byte(`{"success":true,"result":{"messages":[{"id":"raw-cf-1","body":"{\"plain\":\"payload\"}","attempts":1,"lease_id":"lease-raw-1"}]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"result":{"messages":[]}}`))
		case strings.HasSuffix(r.URL.Path, "/messages/ack"):
			var req struct {
				Acks []struct {
					LeaseID string `json:"lease_id"`
				} `json:"acks"`
				Retries []struct {
					LeaseID      string `json:"lease_id"`
					DelaySeconds int    `json:"delay_seconds"`
				} `json:"retries"`
			}
			_ = json.Unmarshal(raw, &req)
			mu.Lock()
			for _, a := range req.Acks {
				acked = append(acked, a.LeaseID)
			}
			if len(req.Retries) > 0 && len(req.Acks) == 0 {
				leaseExtends.Add(1)
			}
			mu.Unlock()
			_, _ = w.Write([]byte(`{"success":true}`))
		}
	}))
	defer srv.Close()

	cf := NewCloudflareProvider(CloudflareConfig{
		BaseURL:      srv.URL,
		AccountID:    "acc",
		QueueID:      "q",
		APIToken:     "tok",
		PollInterval: 20 * time.Millisecond,
	})
	env := Wrap("scandrix.reviews.v1", "", "scandrix.reviews.v1", 1, "ws-cf", 55_000_000, []byte(`{"x":1}`))
	if err := cf.Publish(context.Background(), env); err != nil {
		t.Fatalf("Cloudflare Publish failed: %v", err)
	}
	if sentDelay != 43200 {
		t.Fatalf("expected delay_seconds clamped to 43200, got %v", sentDelay)
	}

	var rawHandled atomic.Bool
	poller := NewCloudflarePoller(cf.Client(), "scandrix.reviews.v1", 15*time.Millisecond, cf.WakeChannel(), func(_ context.Context, e Envelope) error {
		time.Sleep(60 * time.Millisecond)
		if string(e.Payload) != `{"plain":"payload"}` {
			t.Errorf("unexpected raw payload: %s", string(e.Payload))
		}
		rawHandled.Store(true)
		return nil
	}, nil)
	poller.heartbeatInterval = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	poller.Start(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(acked)
		mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	poller.Stop()

	if !rawHandled.Load() {
		t.Fatal("expected raw non-enveloped Cloudflare message to be handled, not dropped")
	}
	if leaseExtends.Load() == 0 {
		t.Fatal("expected Cloudflare lease extension heartbeat during slow handler")
	}
}
