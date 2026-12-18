package scim

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestSCIMService_ConcurrentListAndCreateUsersNoDeadlock(t *testing.T) {
	svc := NewSCIMService(nil)
	svc.SetBearerToken("scim-secret-token")
	wsID := uuid.New()
	svc.SetEntitlement(wsID, nil)

	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 25; j++ {
					req := httptest.NewRequest(http.MethodGet, "/Users", nil)
					req = req.WithContext(WithSCIMWorkspace(req.Context(), wsID))
					rr := httptest.NewRecorder()
					svc.handleListUsers(rr, req)
					if rr.Code != http.StatusOK {
						t.Errorf("expected 200 on concurrent handleListUsers, got %d: %s", rr.Code, rr.Body.String())
						return
					}
				}
			}()
		}
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 15; j++ {
					body := []byte(`{"userName":"alice@example.com","active":true}`)
					req := httptest.NewRequest(http.MethodPost, "/Users", bytes.NewReader(body))
					req = req.WithContext(WithSCIMWorkspace(req.Context(), wsID))
					rr := httptest.NewRecorder()
					svc.handleCreateUser(rr, req)
				}
			}()
		}
		wg.Wait()
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("SCIMService deadlocked on concurrent handleListUsers / handleCreateUser")
	}
}
