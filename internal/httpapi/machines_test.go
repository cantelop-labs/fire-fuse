package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stepandel/fire-fuse/internal/microvm"
)

type creatorFunc func(context.Context, microvm.CreateSpec) (microvm.Machine, error)

func (f creatorFunc) CreateAndStart(ctx context.Context, spec microvm.CreateSpec) (microvm.Machine, error) {
	return f(ctx, spec)
}

func (f creatorFunc) Get(string) (microvm.Machine, error) {
	return microvm.Machine{}, microvm.ErrNotFound
}

func (f creatorFunc) List() ([]microvm.Machine, error) {
	return []microvm.Machine{}, nil
}

func (f creatorFunc) Terminate(context.Context, string) (microvm.Machine, error) {
	return microvm.Machine{}, microvm.ErrNotFound
}

func TestCreateMachine(t *testing.T) {
	now := time.Date(2026, time.July, 20, 20, 0, 0, 0, time.UTC)
	wantMachine := microvm.Machine{
		ID:        "vm-test",
		Profile:   "ubuntu-24",
		VCPUs:     2,
		MemoryMiB: 512,
		State:     microvm.StateRunning,
		Network: microvm.NetworkAssignment{
			GuestIP:   "172.16.0.2",
			GatewayIP: "172.16.0.1",
			Subnet:    "172.16.0.0/30",
			GuestMAC:  "02:fc:ac:10:00:02",
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	var received microvm.CreateSpec
	requestContext := context.WithValue(context.Background(), contextKey{}, "create request")
	handler := NewHandler(creatorFunc(func(ctx context.Context, spec microvm.CreateSpec) (microvm.Machine, error) {
		if got := ctx.Value(contextKey{}); got != "create request" {
			t.Errorf("CreateAndStart() context value = %v, want request context value", got)
		}
		if got := RequestID(ctx); got == "" {
			t.Error("CreateAndStart() context has no request ID")
		}
		received = spec
		return wantMachine, nil
	}))
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(
		http.MethodPost,
		"/v1/vms",
		strings.NewReader(`{"profile":"ubuntu-24","vcpus":2,"memory_mib":512}`),
	).WithContext(requestContext)

	handler.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want %d; body = %s", recorder.Code, http.StatusAccepted, recorder.Body.String())
	}
	wantSpec := microvm.CreateSpec{Profile: "ubuntu-24", VCPUs: 2, MemoryMiB: 512}
	if received != wantSpec {
		t.Errorf("CreateAndStart() spec = %#v, want %#v", received, wantSpec)
	}
	if got, want := recorder.Header().Get("Content-Type"), "application/json"; got != want {
		t.Errorf("Content-Type = %q, want %q", got, want)
	}
	if body := recorder.Body.String(); !strings.Contains(body, `"id":"vm-test"`) ||
		!strings.Contains(body, `"state":"running"`) ||
		!strings.Contains(body, `"network":{"guest_ip":"172.16.0.2","gateway_ip":"172.16.0.1","subnet":"172.16.0.0/30","guest_mac":"02:fc:ac:10:00:02"}`) {
		t.Errorf("body = %s, want machine identity, running state, and network assignment", body)
	}
}

func TestCreateMachineRejectsInvalidJSON(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "malformed", body: `{"profile":`},
		{name: "unknown field", body: `{"profile":"ubuntu-24","vcpus":1,"memory_mib":128,"cpu":1}`},
		{name: "multiple values", body: `{}` + `{}`},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			called := false
			handler := NewHandler(creatorFunc(func(context.Context, microvm.CreateSpec) (microvm.Machine, error) {
				called = true
				return microvm.Machine{}, nil
			}))
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/v1/vms", strings.NewReader(test.body))

			handler.ServeHTTP(recorder, request)

			if recorder.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d", recorder.Code, http.StatusBadRequest)
			}
			if called {
				t.Error("CreateAndStart() was called for invalid JSON")
			}
		})
	}
}

func TestCreateMachineMapsServiceErrors(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{name: "invalid spec", err: microvm.ErrInvalidSpec, wantStatus: http.StatusBadRequest, wantCode: "invalid_request"},
		{name: "unknown profile", err: microvm.ErrUnknownProfile, wantStatus: http.StatusBadRequest, wantCode: "unknown_profile"},
		{name: "admission limit", err: microvm.ErrAdmissionLimit, wantStatus: http.StatusTooManyRequests, wantCode: "admission_limit"},
		{name: "runtime failure", err: microvm.ErrRuntimeUnavailable, wantStatus: http.StatusServiceUnavailable, wantCode: "runtime_unavailable"},
		{name: "missing supervisor", err: microvm.ErrSupervisorUnavailable, wantStatus: http.StatusServiceUnavailable, wantCode: "runtime_unavailable"},
		{name: "state store failure", err: microvm.ErrStateStore, wantStatus: http.StatusInternalServerError, wantCode: "internal_error"},
		{
			name:       "state failure takes precedence",
			err:        errors.Join(microvm.ErrRuntimeUnavailable, microvm.ErrStateStore),
			wantStatus: http.StatusInternalServerError,
			wantCode:   "internal_error",
		},
		{name: "internal failure", err: errors.New("store unavailable"), wantStatus: http.StatusInternalServerError, wantCode: "internal_error"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler := NewHandler(creatorFunc(func(context.Context, microvm.CreateSpec) (microvm.Machine, error) {
				return microvm.Machine{}, test.err
			}))
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(
				http.MethodPost,
				"/v1/vms",
				strings.NewReader(`{"profile":"ubuntu-24","vcpus":1,"memory_mib":128}`),
			)

			handler.ServeHTTP(recorder, request)

			if recorder.Code != test.wantStatus {
				t.Errorf("status = %d, want %d", recorder.Code, test.wantStatus)
			}
			if body := recorder.Body.String(); !strings.Contains(body, `"code":"`+test.wantCode+`"`) {
				t.Errorf("body = %s, want error code %q", body, test.wantCode)
			}
		})
	}
}

func TestMachineResponseIncludesSanitizedFailure(t *testing.T) {
	response := newMachineResponse(microvm.Machine{
		ID:    "vm-failed",
		State: microvm.StateFailed,
		Failure: microvm.Failure{
			Reason: microvm.FailureRuntimeExit,
			RuntimeExit: microvm.RuntimeExit{
				PID:      123,
				ExitCode: 17,
			},
		},
	})

	if response.Failure == nil || response.Failure.Reason != microvm.FailureRuntimeExit {
		t.Fatalf("Failure = %#v, want runtime exit", response.Failure)
	}
	if response.Failure.RuntimeExit == nil {
		t.Fatal("RuntimeExit is nil")
	}
	if response.Failure.RuntimeExit.PID != 123 || response.Failure.RuntimeExit.ExitCode == nil || *response.Failure.RuntimeExit.ExitCode != 17 {
		t.Errorf("RuntimeExit = %#v, want PID 123 and exit code 17", response.Failure.RuntimeExit)
	}
}
