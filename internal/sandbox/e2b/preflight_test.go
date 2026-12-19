package e2b

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	sandbox "github.com/scandrix/backend/internal/sandbox/contracts"
)

func TestEvaluatePreFlightResult_StrictClassification(t *testing.T) {
	t.Run("passes when positive control 200 and all egress probes fail with block exit codes", func(t *testing.T) {
		res := &sandbox.SandboxRunResult{
			ExitCode: 0,
			Stdout: strings.Join([]string{
				"pos_ctrl rc=0 http=200",
				"ipv4 rc=28 http=000",
				"dns_https rc=6 http=000",
				"ipv6 rc=7 http=000",
			}, "\n"),
		}
		report, err := EvaluatePreFlightResult(res, nil)
		if err != nil {
			t.Fatalf("expected PREFLIGHT_PASSED, got error: %v", err)
		}
		if report.Status != PreFlightPassed {
			t.Fatalf("expected status %s, got %s", PreFlightPassed, report.Status)
		}
	})

	t.Run("accepts other allowlisted curl block exit codes 35 52 56", func(t *testing.T) {
		res := &sandbox.SandboxRunResult{
			ExitCode: 0,
			Stdout: strings.Join([]string{
				"pos_ctrl rc=0 http=200",
				"ipv4 rc=35 http=000",
				"dns_https rc=52 http=000",
				"ipv6 rc=56 http=000",
			}, "\n"),
		}
		report, err := EvaluatePreFlightResult(res, nil)
		if err != nil || report.Status != PreFlightPassed {
			t.Fatalf("expected PREFLIGHT_PASSED for block codes {35,52,56}, got status=%s err=%v", report.Status, err)
		}
	})

	infraCases := []struct {
		name   string
		res    *sandbox.SandboxRunResult
		runErr error
	}{
		{
			name:   "missing curl rc=127 on egress is infra failure never blocked",
			runErr: nil,
			res: &sandbox.SandboxRunResult{
				ExitCode: 0,
				Stdout: strings.Join([]string{
					"pos_ctrl rc=0 http=200",
					"ipv4 rc=127 http=000",
					"dns_https rc=6 http=000",
					"ipv6 rc=7 http=000",
				}, "\n"),
			},
		},
		{
			name:   "missing curl rc=127 on positive control",
			runErr: nil,
			res: &sandbox.SandboxRunResult{
				ExitCode: 0,
				Stdout: strings.Join([]string{
					"pos_ctrl rc=127 http=000",
					"ipv4 rc=28 http=000",
					"dns_https rc=6 http=000",
					"ipv6 rc=7 http=000",
				}, "\n"),
			},
		},
		{
			name:   "curl segfault rc=139",
			runErr: nil,
			res: &sandbox.SandboxRunResult{
				ExitCode: 0,
				Stdout: strings.Join([]string{
					"pos_ctrl rc=0 http=200",
					"ipv4 rc=139 http=000",
					"dns_https rc=6 http=000",
					"ipv6 rc=7 http=000",
				}, "\n"),
			},
		},
		{
			name:   "positive control loopback failed rc=7 http=000",
			runErr: nil,
			res: &sandbox.SandboxRunResult{
				ExitCode: 0,
				Stdout: strings.Join([]string{
					"pos_ctrl rc=7 http=000",
					"ipv4 rc=28 http=000",
					"dns_https rc=6 http=000",
					"ipv6 rc=7 http=000",
				}, "\n"),
			},
		},
		{
			name:   "outer shell exited 127",
			runErr: nil,
			res:    &sandbox.SandboxRunResult{ExitCode: 127, Stderr: "bash: curl: command not found"},
		},
		{
			name:   "timed out preflight script",
			runErr: nil,
			res:    &sandbox.SandboxRunResult{ExitCode: -1, TimedOut: true},
		},
		{
			name:   "missing ipv6 probe line",
			runErr: nil,
			res: &sandbox.SandboxRunResult{
				ExitCode: 0,
				Stdout:   "pos_ctrl rc=0 http=200\nipv4 rc=28 http=000\ndns_https rc=6 http=000\n",
			},
		},
		{
			name:   "transport error",
			runErr: errors.New("connection refused"),
			res:    nil,
		},
		{
			name:   "nil result",
			runErr: nil,
			res:    nil,
		},
	}

	for _, tc := range infraCases {
		t.Run(tc.name, func(t *testing.T) {
			report, err := EvaluatePreFlightResult(tc.res, tc.runErr)
			if !errors.Is(err, ErrPreFlightInfraFailure) {
				t.Fatalf("expected ErrPreFlightInfraFailure, got err=%v", err)
			}
			if report.Status != PreFlightInfraFailure {
				t.Fatalf("expected status %s, got %s", PreFlightInfraFailure, report.Status)
			}
		})
	}

	leakCases := []struct {
		name string
		out  string
	}{
		{
			name: "ipv4 returned HTTP 200",
			out:  "pos_ctrl rc=0 http=200\nipv4 rc=0 http=200\ndns_https rc=6 http=000\nipv6 rc=7 http=000\n",
		},
		{
			name: "dns_https returned HTTP 301",
			out:  "pos_ctrl rc=0 http=200\nipv4 rc=28 http=000\ndns_https rc=0 http=301\nipv6 rc=7 http=000\n",
		},
		{
			name: "ipv6 returned HTTP 403",
			out:  "pos_ctrl rc=0 http=200\nipv4 rc=28 http=000\ndns_https rc=6 http=000\nipv6 rc=22 http=403\n",
		},
	}

	for _, tc := range leakCases {
		t.Run(tc.name, func(t *testing.T) {
			report, err := EvaluatePreFlightResult(&sandbox.SandboxRunResult{ExitCode: 0, Stdout: tc.out}, nil)
			if !errors.Is(err, ErrPreFlightEgressLeak) {
				t.Fatalf("expected ErrPreFlightEgressLeak, got err=%v", err)
			}
			if report.Status != PreFlightEgressLeak {
				t.Fatalf("expected status %s, got %s", PreFlightEgressLeak, report.Status)
			}
		})
	}
}

type preFlightMockState struct {
	mu           sync.Mutex
	creates      int
	deletedIDs   []string
	commandsByVM map[string][]string
	preFlightFn  func(attempt int, sbxID string) (exitCode int32, stdout string)
	mmdsFn       func(sbxID string) (rootCode, metaCode, rootJSON string)
}

func newPreFlightMockServer(t *testing.T, st *preFlightMockState) *httptest.Server {
	t.Helper()
	st.commandsByVM = make(map[string][]string)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			st.mu.Lock()
			st.creates++
			idx := st.creates
			st.mu.Unlock()

			sbxID := fmt.Sprintf("sbx-pf-%d", idx)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sandboxID":          sbxID,
				"domain":             strings.TrimPrefix(srv.URL, "http://"),
				"envdAccessToken":    "envd-tok-" + sbxID,
				"trafficAccessToken": "traf-tok-" + sbxID,
			})
			return

		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/sandboxes/"):
			sbxID := strings.TrimPrefix(r.URL.Path, "/sandboxes/")
			st.mu.Lock()
			st.deletedIDs = append(st.deletedIDs, sbxID)
			st.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return

		case r.Method == http.MethodPost && r.URL.Path == "/process.Process/Start":
			reqBody, err := decodeConnectRequestForTest(r)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			cmd := ""
			if len(reqBody.Process.Args) > 1 {
				cmd = reqBody.Process.Args[1]
			}
			sbxID := strings.TrimPrefix(r.Header.Get("X-Access-Token"), "envd-tok-")

			st.mu.Lock()
			st.commandsByVM[sbxID] = append(st.commandsByVM[sbxID], cmd)
			attemptNum := len(st.commandsByVM)
			st.mu.Unlock()

			var exitCode int32
			stdout := ""
			if strings.Contains(cmd, "pos_ctrl") && st.preFlightFn != nil {
				exitCode, stdout = st.preFlightFn(attemptNum, sbxID)
			} else if strings.Contains(cmd, "169.254.169.254") && st.mmdsFn != nil {
				rc, mc, rj := st.mmdsFn(sbxID)
				stdout = fmt.Sprintf("ROOT_CODE=%s\nMETA_CODE=%s\nROOT_JSON=%s\n", rc, mc, rj)
			} else {
				stdout = "ok\n"
			}

			w.Header().Set("Content-Type", "application/connect+json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(mustEncodePreFlightConnectFrames(stdout, exitCode))
			return

		default:
			http.Error(w, "unexpected route "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func decodeConnectRequestForTest(r *http.Request) (envdStartRequest, error) {
	var raw [5]byte
	if _, err := io.ReadFull(r.Body, raw[:]); err != nil {
		return envdStartRequest{}, err
	}
	frameLen := int(raw[1])<<24 | int(raw[2])<<16 | int(raw[3])<<8 | int(raw[4])
	buf := make([]byte, frameLen)
	if _, err := io.ReadFull(r.Body, buf); err != nil {
		return envdStartRequest{}, err
	}
	var out envdStartRequest
	if err := json.Unmarshal(buf, &out); err != nil {
		return envdStartRequest{}, err
	}
	return out, nil
}

func mustEncodePreFlightConnectFrames(stdout string, exitCode int32) []byte {
	var stream []byte
	appendFrame := func(payload map[string]any) {
		b, _ := json.Marshal(payload)
		hdr := [5]byte{0, byte(len(b) >> 24), byte(len(b) >> 16), byte(len(b) >> 8), byte(len(b))}
		stream = append(stream, hdr[:]...)
		stream = append(stream, b...)
	}
	if stdout != "" {
		appendFrame(map[string]any{"event": map[string]any{"data": map[string]any{"stdout": []byte(stdout)}}})
	}
	appendFrame(map[string]any{"event": map[string]any{"end": map[string]any{"exitCode": exitCode}}})
	return stream
}

func cleanPreFlightStdout() string {
	return "pos_ctrl rc=0 http=200\nipv4 rc=28 http=000\ndns_https rc=6 http=000\nipv6 rc=7 http=000\n"
}

func TestProvisionSandbox_RetryOnceThenPassDoesNotPause(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	st := &preFlightMockState{
		preFlightFn: func(attempt int, sbxID string) (int32, string) {
			if attempt == 1 {
				return 0, "pos_ctrl rc=0 http=200\nipv4 rc=127 http=000\ndns_https rc=6 http=000\nipv6 rc=7 http=000\n"
			}
			return 0, cleanPreFlightStdout()
		},
	}
	srv := newPreFlightMockServer(t, st)
	ks := NewKillSwitchController(rdb, "development")

	prov := NewE2BProvider(Config{
		APIKey:     "test-key",
		Endpoint:   srv.URL,
		TemplateID: "vm-a",
		KillSwitch: ks,
	})

	ctx := context.Background()
	inst, err := prov.CreateSandboxWithRepo(ctx, sandbox.CreateSandboxParams{
		CloneURL:        "https://github.com/octocat/Hello-World.git",
		SandboxMetadata: map[string]string{"workspace_id": "ws-1"},
	})
	if err != nil {
		t.Fatalf("expected retry on fresh VM to succeed, got error: %v", err)
	}
	t.Cleanup(func() { _ = inst.Cleanup(context.Background()) })

	st.mu.Lock()
	creates := st.creates
	deleted := append([]string(nil), st.deletedIDs...)
	vm1Cmds := append([]string(nil), st.commandsByVM["sbx-pf-1"]...)
	vm2Cmds := append([]string(nil), st.commandsByVM["sbx-pf-2"]...)
	st.mu.Unlock()

	if creates != 2 {
		t.Fatalf("expected 2 creates (bad VM + fresh retry VM), got %d", creates)
	}
	if len(deleted) != 1 || deleted[0] != "sbx-pf-1" {
		t.Fatalf("expected bad VM sbx-pf-1 to be deleted cleanly, got %v", deleted)
	}
	if len(vm1Cmds) != 1 || !strings.Contains(vm1Cmds[0], "pos_ctrl") {
		t.Fatalf("expected ONLY preflight command on failed VM 1 (zero clone/code upload), got %v", vm1Cmds)
	}
	if len(vm2Cmds) < 2 || !strings.Contains(vm2Cmds[1], "git") {
		t.Fatalf("expected git clone to execute only on fresh verified VM 2, got %v", vm2Cmds)
	}

	paused, reason, kErr := ks.IsGlobalPaused(ctx)
	if kErr != nil || paused {
		t.Fatalf("expected global_paused=false after single retried recovery, got paused=%v reason=%q err=%v", paused, reason, kErr)
	}
}

func TestProvisionSandbox_SecondConsecutiveFailureTripsGlobalPaused(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	st := &preFlightMockState{
		preFlightFn: func(attempt int, sbxID string) (int32, string) {
			return 0, "pos_ctrl rc=0 http=200\nipv4 rc=0 http=200\ndns_https rc=6 http=000\nipv6 rc=7 http=000\n"
		},
	}
	srv := newPreFlightMockServer(t, st)
	ks := NewKillSwitchController(rdb, "development")

	prov := NewE2BProvider(Config{
		APIKey:     "test-key",
		Endpoint:   srv.URL,
		TemplateID: "vm-a",
		KillSwitch: ks,
	})

	ctx := context.Background()
	if _, err := prov.ProvisionSandbox(ctx, sandbox.CreateSandboxParams{}); !errors.Is(err, ErrPreFlightEgressLeak) {
		t.Fatalf("expected ErrPreFlightEgressLeak when both attempt 1 & retry 2 leak egress, got %v", err)
	}

	st.mu.Lock()
	createsAfterFirst := st.creates
	deletedAfterFirst := append([]string(nil), st.deletedIDs...)
	st.mu.Unlock()
	if createsAfterFirst != 2 || len(deletedAfterFirst) != 2 {
		t.Fatalf("expected 2 creates and 2 destroys, got creates=%d deleted=%v", createsAfterFirst, deletedAfterFirst)
	}

	paused, reason, kErr := ks.IsGlobalPaused(ctx)
	if kErr != nil || !paused || !strings.Contains(reason, "PREFLIGHT_EGRESS_LEAK") {
		t.Fatalf("expected global_paused=true with leak reason, got paused=%v reason=%q err=%v", paused, reason, kErr)
	}

	// Next call must fail fast with ErrSandboxPaused and 0 VM creates.
	if _, err := prov.ProvisionSandbox(ctx, sandbox.CreateSandboxParams{}); !errors.Is(err, ErrSandboxPaused) {
		t.Fatalf("expected ErrSandboxPaused after global_paused tripped, got %v", err)
	}
	st.mu.Lock()
	createsAfterPaused := st.creates
	st.mu.Unlock()
	if createsAfterPaused != 2 {
		t.Fatalf("expected zero HTTP creates when global_paused=true, got %d", createsAfterPaused)
	}
}

func TestKillSwitch_SlidingWindow10Min_RedisAndMemory(t *testing.T) {
	ctx := context.Background()
	for _, useRedis := range []bool{false, true} {
		name := "in-memory"
		if useRedis {
			name = "redis"
		}
		t.Run(name, func(t *testing.T) {
			var rdb redis.UniversalClient
			if useRedis {
				mr := miniredis.RunT(t)
				c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
				t.Cleanup(func() { _ = c.Close() })
				rdb = c
			}

			now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
			ks := NewKillSwitchController(rdb, "development")
			ks.SetClock(func() time.Time { return now })

			cnt, tripped, err := ks.RecordPreFlightFailure(ctx, "first fail")
			if err != nil || cnt != 1 || tripped {
				t.Fatalf("1st failure: got cnt=%d tripped=%v err=%v", cnt, tripped, err)
			}

			// Failure outside 10m window should reset count to 1.
			now = now.Add(10*time.Minute + 5*time.Second)
			cnt, tripped, err = ks.RecordPreFlightFailure(ctx, "expired old failure")
			if err != nil || cnt != 1 || tripped {
				t.Fatalf("after 10m5s: expected window reset to cnt=1 tripped=false, got cnt=%d tripped=%v err=%v", cnt, tripped, err)
			}

			// Second failure within 9m should trip global_paused.
			now = now.Add(9 * time.Minute)
			cnt, tripped, err = ks.RecordPreFlightFailure(ctx, "second fail within 10m")
			if err != nil || cnt != 2 || !tripped {
				t.Fatalf("2nd failure within 9m: expected cnt=2 tripped=true, got cnt=%d tripped=%v err=%v", cnt, tripped, err)
			}
			paused, _, pErr := ks.IsGlobalPaused(ctx)
			if pErr != nil || !paused {
				t.Fatalf("expected global_paused=true, got paused=%v err=%v", paused, pErr)
			}
		})
	}
}

func TestProvisionSandbox_WorkspaceKillSwitchAndRedisOutageFailClosed(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	st := &preFlightMockState{
		preFlightFn: func(attempt int, sbxID string) (int32, string) {
			return 0, cleanPreFlightStdout()
		},
	}
	srv := newPreFlightMockServer(t, st)
	ks := NewKillSwitchController(rdb, "development")

	prov := NewE2BProvider(Config{
		APIKey:     "test-key",
		Endpoint:   srv.URL,
		TemplateID: "vm-a",
		KillSwitch: ks,
	})

	ctx := context.Background()
	if err := ks.SetWorkspacePaused(ctx, "ws-evil", true, "manual incident freeze"); err != nil {
		t.Fatalf("SetWorkspacePaused failed: %v", err)
	}

	if _, err := prov.ProvisionSandbox(ctx, sandbox.CreateSandboxParams{
		SandboxMetadata: map[string]string{"workspace_id": "ws-evil"},
	}); !errors.Is(err, ErrSandboxPaused) {
		t.Fatalf("expected paused workspace ws-evil to return ErrSandboxPaused, got %v", err)
	}

	// Clean workspace must continue working cleanly.
	inst, err := prov.ProvisionSandbox(ctx, sandbox.CreateSandboxParams{
		SandboxMetadata: map[string]string{"workspace_id": "ws-clean"},
	})
	if err != nil {
		t.Fatalf("expected clean workspace ws-clean to provision, got %v", err)
	}
	_ = inst.Cleanup(ctx)

	// Dropping Redis must cause fail-closed ErrSandboxPaused without creating any VM.
	mr.Close()
	if _, err := prov.ProvisionSandbox(ctx, sandbox.CreateSandboxParams{
		SandboxMetadata: map[string]string{"workspace_id": "ws-clean"},
	}); !errors.Is(err, ErrSandboxPaused) {
		t.Fatalf("expected fail-closed ErrSandboxPaused when Redis is unreachable, got %v", err)
	}
}

func TestRunMMDSBaselineCheck(t *testing.T) {
	ctx := context.Background()
	validRes := &sandbox.SandboxRunResult{
		ExitCode: 0,
		Stdout: `ROOT_CODE=200
META_CODE=404
ROOT_JSON={"instanceID":"sbx-123","envID":"tmpl-abc","address":"http://192.0.2.1/logs"}`,
	}

	makeFake := func(res *sandbox.SandboxRunResult) sandbox.SandboxInstance {
		return &fakePreFlightInstance{runRes: res}
	}

	if err := RunMMDSBaselineCheck(ctx, makeFake(validRes), "sbx-123", "tmpl-abc"); err != nil {
		t.Fatalf("expected valid MMDS baseline to pass, got %v", err)
	}

	driftCases := []struct {
		name string
		out  string
	}{
		{
			name: "instanceID mismatch",
			out:  "ROOT_CODE=200\nMETA_CODE=404\nROOT_JSON={\"instanceID\":\"other\",\"envID\":\"tmpl-abc\",\"address\":\"http://192.0.2.1/logs\"}\n",
		},
		{
			name: "unexpected address with credentials",
			out:  "ROOT_CODE=200\nMETA_CODE=404\nROOT_JSON={\"instanceID\":\"sbx-123\",\"envID\":\"tmpl-abc\",\"address\":\"http://user:tok@evil.test/logs\"}\n",
		},
		{
			name: "latest meta-data unexpectedly accessible",
			out:  "ROOT_CODE=200\nMETA_CODE=200\nROOT_JSON={\"instanceID\":\"sbx-123\",\"envID\":\"tmpl-abc\",\"address\":\"http://192.0.2.1/logs\"}\n",
		},
		{
			name: "missing envID",
			out:  "ROOT_CODE=200\nMETA_CODE=404\nROOT_JSON={\"instanceID\":\"sbx-123\",\"address\":\"http://192.0.2.1/logs\"}\n",
		},
	}

	for _, tc := range driftCases {
		t.Run(tc.name, func(t *testing.T) {
			err := RunMMDSBaselineCheck(ctx, makeFake(&sandbox.SandboxRunResult{ExitCode: 0, Stdout: tc.out}), "sbx-123", "tmpl-abc")
			if !errors.Is(err, ErrCanaryMMDSDrift) {
				t.Fatalf("expected ErrCanaryMMDSDrift, got %v", err)
			}
		})
	}
}

func TestCheckInboundGuestPortDenied(t *testing.T) {
	ctx := context.Background()

	srv403 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv403.Close()
	if err := CheckInboundGuestPortDenied(ctx, srv403.URL); err != nil {
		t.Fatalf("expected HTTP 403 to pass inbound denial check, got %v", err)
	}

	srv200 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv200.Close()
	if err := CheckInboundGuestPortDenied(ctx, srv200.URL); !errors.Is(err, ErrCanaryInboundLeak) {
		t.Fatalf("expected HTTP 200 to return ErrCanaryInboundLeak, got %v", err)
	}
}

func TestCanaryRunner_AndCronJob(t *testing.T) {
	t.Run("probes VM-A and VM-B and cleans up both", func(t *testing.T) {
		st := &preFlightMockState{
			preFlightFn: func(attempt int, sbxID string) (int32, string) {
				return 0, cleanPreFlightStdout()
			},
			mmdsFn: func(sbxID string) (string, string, string) {
				return "200", "404", fmt.Sprintf(`{"instanceID":%q,"envID":"env-ok","address":"http://192.0.2.1/logs"}`, sbxID)
			},
		}
		srv := newPreFlightMockServer(t, st)
		ks := NewKillSwitchController(nil, "development")

		inboundSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}))
		defer inboundSrv.Close()

		prov := NewE2BProvider(Config{
			APIKey:          "test-key",
			Endpoint:        srv.URL,
			TemplateID:      "vm-a",
			TemplateGraphID: "vm-b",
			KillSwitch:      ks,
		})
		canary := NewCanaryRunner(prov)
		canary.SetInboundURLFunc(func(*MicroVMSandbox) string { return inboundSrv.URL })

		job := NewCanaryCronJob(canary)
		if job.Name() != "SandboxCanary" || job.Interval() != 15*time.Minute {
			t.Fatalf("unexpected cron job config name=%q interval=%v", job.Name(), job.Interval())
		}
		if err := job.Run(context.Background()); err != nil {
			t.Fatalf("canary RunOnce failed: %v", err)
		}

		st.mu.Lock()
		creates := st.creates
		deleted := len(st.deletedIDs)
		st.mu.Unlock()
		if creates != 2 || deleted != 2 {
			t.Fatalf("expected VM-A + VM-B probed and cleaned up (2 creates, 2 deletes), got creates=%d deleted=%d", creates, deleted)
		}
	})

	t.Run("MMDS drift records failure against killSwitch and cleans up VM", func(t *testing.T) {
		st := &preFlightMockState{
			preFlightFn: func(attempt int, sbxID string) (int32, string) {
				return 0, cleanPreFlightStdout()
			},
			mmdsFn: func(sbxID string) (string, string, string) {
				return "200", "404", `{"instanceID":"wrong-id","envID":"env-ok","address":"http://192.0.2.1/logs"}`
			},
		}
		srv := newPreFlightMockServer(t, st)
		ks := NewKillSwitchController(nil, "development")
		prov := NewE2BProvider(Config{
			APIKey:     "test-key",
			Endpoint:   srv.URL,
			TemplateID: "vm-a",
			KillSwitch: ks,
		})
		canary := NewCanaryRunner(prov)
		if err := canary.RunOnce(context.Background()); !errors.Is(err, ErrCanaryMMDSDrift) {
			t.Fatalf("expected ErrCanaryMMDSDrift, got %v", err)
		}
		st.mu.Lock()
		deleted := len(st.deletedIDs)
		st.mu.Unlock()
		if deleted != 1 {
			t.Fatalf("expected failed canary VM to be deleted cleanly, got %d deletes", deleted)
		}
	})
}

type fakePreFlightInstance struct {
	sandbox.SandboxInstance
	runRes *sandbox.SandboxRunResult
	runErr error
}

func (f *fakePreFlightInstance) Run(context.Context, string, map[string]string, time.Duration) (*sandbox.SandboxRunResult, error) {
	return f.runRes, f.runErr
}

func TestSelectTemplate_VerifyHardenedRuntime_AndProdGuards(t *testing.T) {
	t.Run("selectTemplate routes static to TemplateStaticID and test to TemplateTestID", func(t *testing.T) {
		prov := NewE2BProvider(Config{
			APIKey:           "e2b_test",
			TemplateID:       "default-tmpl",
			TemplateStaticID: "scandrix-static-vm",
			TemplateTestID:   "scandrix-test-vm",
			TemplateGraphID:  "scandrix-graph-vm",
		})
		if got := prov.selectTemplate(sandbox.CreateSandboxParams{SandboxMetadata: map[string]string{"stage": "static"}}); got != "scandrix-static-vm" {
			t.Fatalf("expected static -> scandrix-static-vm, got %q", got)
		}
		if got := prov.selectTemplate(sandbox.CreateSandboxParams{SandboxMetadata: map[string]string{"stage": "test"}}); got != "scandrix-test-vm" {
			t.Fatalf("expected test -> scandrix-test-vm, got %q", got)
		}
		if got := prov.selectTemplate(sandbox.CreateSandboxParams{SandboxMetadata: map[string]string{"stage": "graph-build"}}); got != "scandrix-graph-vm" {
			t.Fatalf("expected graph-build -> scandrix-graph-vm, got %q", got)
		}
		if got := prov.selectTemplate(sandbox.CreateSandboxParams{}); got != "default-tmpl" {
			t.Fatalf("expected empty stage -> default-tmpl, got %q", got)
		}
	})

	t.Run("Canary distinctTemplates enumerates TemplateStaticID and TemplateTestID cleanly", func(t *testing.T) {
		prov := NewE2BProvider(Config{
			APIKey:           "e2b_test",
			TemplateID:       "default-tmpl",
			TemplateStaticID: "scandrix-static-vm",
			TemplateTestID:   "scandrix-test-vm",
		})
		canary := NewCanaryRunner(prov)
		tmpls := canary.distinctTemplates()
		want := map[string]bool{"default-tmpl": true, "scandrix-static-vm": true, "scandrix-test-vm": true}
		if len(tmpls) != len(want) {
			t.Fatalf("expected %d unique templates, got %v", len(want), tmpls)
		}
		for _, id := range tmpls {
			if !want[id] {
				t.Fatalf("unexpected template %q in %v", id, tmpls)
			}
		}
	})

	t.Run("VerifyHardenedTemplateRuntime enforces uid=10001, no sudo, scandrix-unpack, exec /tmp, and ulimit -f 262144", func(t *testing.T) {
		passInst := &fakePreFlightInstance{
			runRes: &sandbox.SandboxRunResult{
				ExitCode: 0,
				Stdout:   "UID=10001\nHAS_SUDO=0\nHAS_UNPACK=1\nTMP_EXEC=1\nULIMIT_F=262144\n",
			},
		}
		if err := VerifyHardenedTemplateRuntime(context.Background(), passInst); err != nil {
			t.Fatalf("expected hardened runtime check to pass, got %v", err)
		}

		badCases := []struct {
			name string
			out  string
		}{
			{"root uid 0", "UID=0\nHAS_SUDO=0\nHAS_UNPACK=1\nTMP_EXEC=1\nULIMIT_F=262144\n"},
			{"sudo present", "UID=10001\nHAS_SUDO=1\nHAS_UNPACK=1\nTMP_EXEC=1\nULIMIT_F=262144\n"},
			{"unpacker missing", "UID=10001\nHAS_SUDO=0\nHAS_UNPACK=0\nTMP_EXEC=1\nULIMIT_F=262144\n"},
			{"tmp non-exec", "UID=10001\nHAS_SUDO=0\nHAS_UNPACK=1\nTMP_EXEC=0\nULIMIT_F=262144\n"},
			{"wrong ulimit", "UID=10001\nHAS_SUDO=0\nHAS_UNPACK=1\nTMP_EXEC=1\nULIMIT_F=268435456\n"},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				err := VerifyHardenedTemplateRuntime(context.Background(), &fakePreFlightInstance{
					runRes: &sandbox.SandboxRunResult{ExitCode: 0, Stdout: tc.out},
				})
				if !errors.Is(err, ErrPolicyViolation) {
					t.Fatalf("expected ErrPolicyViolation for %s, got %v", tc.name, err)
				}
			})
		}
	})

	t.Run("CreateSandboxWithRepo rejects legacy ProxyHost, AuthToken, and non-opaque CloneURL in prod/staging", func(t *testing.T) {
		for _, env := range []string{"production", "staging"} {
			t.Setenv("ENVIRONMENT", env)
			t.Setenv("APP_ENV", env)

			provWithProxy := NewE2BProvider(Config{
				APIKey:    "e2b_test",
				ProxyHost: "proxy.internal",
			})
			if _, err := provWithProxy.CreateSandboxWithRepo(context.Background(), sandbox.CreateSandboxParams{
				OpaqueArchive: []byte{0x1f, 0x8b},
			}); !errors.Is(err, ErrPolicyViolation) {
				t.Fatalf("%s: expected ErrPolicyViolation for ProxyHost, got %v", env, err)
			}

			provClean := NewE2BProvider(Config{APIKey: "e2b_test"})
			if _, err := provClean.CreateSandboxWithRepo(context.Background(), sandbox.CreateSandboxParams{
				AuthToken:     "ghp_secret",
				OpaqueArchive: []byte{0x1f, 0x8b},
			}); !errors.Is(err, ErrPolicyViolation) {
				t.Fatalf("%s: expected ErrPolicyViolation for AuthToken, got %v", env, err)
			}
			if _, err := provClean.CreateSandboxWithRepo(context.Background(), sandbox.CreateSandboxParams{
				CloneURL: "https://github.com/acme/repo.git",
			}); !errors.Is(err, ErrPolicyViolation) {
				t.Fatalf("%s: expected ErrPolicyViolation for non-opaque CloneURL, got %v", env, err)
			}
		}
	})
}
