package controllers

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/storage"
	"github.com/scandrix/backend/internal/verify"
	"github.com/scandrix/backend/pkg/models"
)

func TestVerifyController_RBACAndStoreFailClosed(t *testing.T) {
	pe := rbac.NewPolicyEngine()
	ctrl := NewVerifyController(nil, nil, nil, nil, nil)
	router := ctrl.Routes(pe)

	wsID := uuid.New()
	userID := uuid.New()
	repoID := uuid.New()

	// Viewer cannot create runs or mutate verify configs
	if rec := invokeControllerAs(router, wsID, userID, models.RoleViewer, http.MethodPost, "/runs", `{"repository_id":"`+repoID.String()+`"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("Viewer POST /runs expected 403, got %d", rec.Code)
	}
	if rec := invokeControllerAs(router, wsID, userID, models.RoleViewer, http.MethodPut, "/config/"+repoID.String(), `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("Viewer PUT /config expected 403, got %d", rec.Code)
	}
	// Member cannot configure schedules or update coding environment specs (ManageWorkspace required)
	if rec := invokeControllerAs(router, wsID, userID, models.RoleMember, http.MethodPost, "/schedules", `{"cron_expr":"0 6 * * *"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("Member POST /schedules expected 403, got %d", rec.Code)
	}
	if rec := invokeControllerAs(router, wsID, userID, models.RoleMember, http.MethodPut, "/environments/"+uuid.NewString()+"/verify-spec", `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("Member PUT /environments/verify-spec expected 403, got %d", rec.Code)
	}
	// Member with valid permissions gets 503 when DB store is uninitialized
	if rec := invokeControllerAs(router, wsID, userID, models.RoleMember, http.MethodGet, "/runs", ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("Member GET /runs expected 503, got %d", rec.Code)
	}
}

type stubVerifyLifecycleStore struct {
	run          verify.VerifyRun
	updateErr    error
	createCount  int
	stateUpdated bool
}

func (s *stubVerifyLifecycleStore) CreateRun(_ context.Context, run verify.VerifyRun) (*verify.VerifyRun, error) {
	s.createCount++
	run.ID = uuid.New()
	s.run = run
	return &run, nil
}

func (s *stubVerifyLifecycleStore) GetRunWithExecutions(_ context.Context, _, runID uuid.UUID, _ storage.RawMediaStorage) (*verify.VerifyRun, []verify.ScenarioExecution, error) {
	if s.run.ID != runID {
		return nil, nil, verify.ErrRunNotFound
	}
	return &s.run, []verify.ScenarioExecution{{ID: uuid.New(), Outcome: verify.OutcomePassed, ActionsUsed: 1}}, nil
}

func (s *stubVerifyLifecycleStore) SaveScenarioExecution(_ context.Context, exec verify.ScenarioExecution) (*verify.ScenarioExecution, error) {
	exec.ID = uuid.New()
	return &exec, nil
}

func (s *stubVerifyLifecycleStore) RecordOrDedupFinding(_ context.Context, f verify.VerifyFinding) (*verify.VerifyFinding, error) {
	return &f, nil
}

func (s *stubVerifyLifecycleStore) UpdateRunState(_ context.Context, _, _ uuid.UUID, _ verify.VerifyStage, _ verify.VerifyOutcome, _ int, _ string) error {
	s.stateUpdated = true
	return s.updateErr
}

type failingVerifyOutbox struct {
	err error
}

func (f *failingVerifyOutbox) InsertOutboxEvent(_ context.Context, _ *models.OutboxRecord) error {
	return f.err
}

func TestVerifyController_OutboxAndUpdateStateErrorsPropagate(t *testing.T) {
	pe := rbac.NewPolicyEngine()
	wsID := uuid.New()
	userID := uuid.New()
	repoID := uuid.New()

	st := &stubVerifyLifecycleStore{}
	outbox := &failingVerifyOutbox{err: errors.New("outbox insert failed")}
	ctrl := NewVerifyController(nil, nil, nil, nil, nil).WithVerifyTestOverrides(st, outbox)
	router := ctrl.Routes(pe)

	// Outbox enqueue failure returns 500 rather than silently swallowing error
	recCreate := invokeControllerAs(router, wsID, userID, models.RoleMember, http.MethodPost, "/runs", `{"repository_id":"`+repoID.String()+`","run_type":"user_journey"}`)
	if recCreate.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when InsertOutboxEvent fails, got %d: %s", recCreate.Code, recCreate.Body.String())
	}

	// Execution finalization UpdateRunState failure returns 500 rather than 200 OK
	st.updateErr = errors.New("update run state failed")
	recExec := invokeControllerAs(router, wsID, userID, models.RoleMember, http.MethodPost, "/runs/"+st.run.ID.String()+"/executions", `{"execution":{"outcome":"passed","actions_used":1},"finish_stage":true}`)
	if recExec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when UpdateRunState fails, got %d: %s", recExec.Code, recExec.Body.String())
	}
	if !st.stateUpdated {
		t.Fatal("expected UpdateRunState to be invoked")
	}
}
