package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSCMThreadPublisher_BlocksPrivateBaseURLSSRF(t *testing.T) {
	pub := NewSCMThreadPublisher(SCMThreadPublisherConfig{
		Platform: PlatformGitHub,
		BaseURL:  "http://169.254.169.254/latest",
		Token:    "tok",
	}, nil)

	_, errs := pub.PublishBatch(context.Background(), "owner/repo", 1, []PublishCommentPayload{
		{SuggestionID: "s1", Body: "msg", CommitSHA: "abc", FilePath: "main.go", EndLine: 1},
	})
	require.NotEmpty(t, errs)
	require.Contains(t, errs[0].Error(), "blocked unsafe SCM publisher URL")
}

func TestSCMThreadPublisher_BoundsOversizedErrorAndJSONResponses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "oversize-error") {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(strings.Repeat("E", maxSCMErrorBodyBytes+4096)))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":1,"html_url":"https://github.com/o/r/pull/1","body":"` + strings.Repeat("A", maxSCMResponseBodyBytes+4096) + `"}`))
	}))
	defer srv.Close()

	errPub := &SCMThreadPublisher{
		cfg:        SCMThreadPublisherConfig{Platform: PlatformGitHub, BaseURL: srv.URL + "/oversize-error", Token: "tok"},
		httpClient: srv.Client(),
	}
	err := errPub.ResolveThread(context.Background(), "o/r", 1, "thread-1")
	require.Error(t, err)
	require.Contains(t, err.Error(), "... (truncated)")
	require.Less(t, len(err.Error()), maxSCMErrorBodyBytes+256)

	jsonPub := NewSCMThreadPublisher(SCMThreadPublisherConfig{
		Platform: PlatformGitHub,
		BaseURL:  srv.URL + "/oversize-json",
		Token:    "tok",
	}, srv.Client())
	jsonPub.cfg.MaxRetries = 0
	_, errs := jsonPub.PublishBatch(context.Background(), "o/r", 1, []PublishCommentPayload{
		{SuggestionID: "s1", Body: "msg", CommitSHA: "abc", FilePath: "main.go", EndLine: 1},
	})
	require.NotEmpty(t, errs)
}
