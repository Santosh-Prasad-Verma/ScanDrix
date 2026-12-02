package audit

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSIEMExporter_StreamingFormats(t *testing.T) {
	var receivedCount int64
	var lastBody string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		lastBody = string(body)
		atomic.AddInt64(&receivedCount, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	streamer := NewSIEMAuditStreamer()
	cfg := SIEMExporterConfig{
		EndpointURL:   server.URL,
		Format:        ExportFormatCEF,
		BatchSize:     2,
		FlushInterval: 50 * time.Millisecond,
		Timeout:       2 * time.Second,
	}

	exporter := NewSIEMExporter(streamer, cfg)
	defer exporter.Close()

	ev1 := streamer.RecordEvent(uuid.New(), "usr-1", "user@scandrix.dev", "127.0.0.1", ActionUpdate, "Rules", "rule-1", "old", "new")
	ev2 := streamer.RecordEvent(uuid.New(), "usr-2", "admin@scandrix.dev", "127.0.0.1", ActionDelete, "Rules", "rule-2", "active", "deleted")

	err := exporter.Send(ev1)
	require.NoError(t, err)
	err = exporter.Send(ev2)
	require.NoError(t, err)

	// Wait for batch flush
	time.Sleep(150 * time.Millisecond)

	assert.True(t, atomic.LoadInt64(&receivedCount) >= 1)
	assert.Contains(t, lastBody, "CEF:0|Scandrix|EnterprisePlatform")
	assert.Contains(t, lastBody, "user@scandrix.dev")
}

func TestSIEMFormatters_PreventLogInjection(t *testing.T) {
	ev := EnterpriseAuditEvent{
		EventID:      uuid.New(),
		WorkspaceID:  uuid.New(),
		ActorEmail:   "bad\"actor\r\n=evil@example.com",
		ClientIP:     "1.2.3.4\nmsg=pwned",
		Action:       "UPDATE|INJECT\nNEWLINE",
		ResourceType: "Rule]",
		ResourceID:   "r-1] foo=bar",
		OldValue:     "a=1\nb|2",
		NewValue:     "c=3\rd\\4",
		Timestamp:    time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
		Hash:         "deadbeef\"",
	}

	cef := FormatCEF(ev)
	assert.False(t, strings.ContainsAny(cef, "\r\n"), "CEF must strip newlines")
	assert.Contains(t, cef, "UPDATE\\|INJECT NEWLINE")
	assert.Contains(t, cef, "a\\=1")

	rfc := FormatRFC5424(ev)
	assert.False(t, strings.ContainsAny(rfc, "\r\n"), "RFC5424 must strip newlines")
	assert.Contains(t, rfc, "actor=\"bad\\\"actor  =evil@example.com\"")
	assert.NotContains(t, rfc, `actor="bad"actor`)
}
