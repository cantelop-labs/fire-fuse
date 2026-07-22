package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stepandel/fire-fuse/internal/httpapi"
	"github.com/stepandel/fire-fuse/internal/microvm"
)

type fakeRuntime struct {
	validateErr error
	startErr    error
	stopErrors  []error
	starts      []microvm.Machine
	stops       []microvm.Machine
	running     map[string]bool
}

func newFakeRuntime() *fakeRuntime {
	return &fakeRuntime{running: make(map[string]bool)}
}

func (r *fakeRuntime) Validate(microvm.CreateSpec) error {
	return r.validateErr
}

func (r *fakeRuntime) Start(
	_ context.Context,
	machine microvm.Machine,
	_ microvm.RuntimeCheckpoint,
) (microvm.RuntimeInfo, error) {
	r.starts = append(r.starts, machine)
	if r.startErr != nil {
		return microvm.RuntimeInfo{}, r.startErr
	}
	r.running[machine.ID] = true
	return microvm.RuntimeInfo{}, nil
}

func (r *fakeRuntime) Stop(
	_ context.Context,
	machine microvm.Machine,
	_ microvm.RuntimeCheckpoint,
) error {
	r.stops = append(r.stops, machine)
	call := len(r.stops) - 1
	if call < len(r.stopErrors) && r.stopErrors[call] != nil {
		return r.stopErrors[call]
	}
	delete(r.running, machine.ID)
	return nil
}

func (r *fakeRuntime) IsRunning(id string) bool {
	return r.running[id]
}

func (r *fakeRuntime) RuntimeDone(string) (<-chan struct{}, bool) {
	return nil, false
}

func (r *fakeRuntime) RuntimeExit(string) (microvm.RuntimeExit, bool) {
	return microvm.RuntimeExit{}, false
}

type machineBody struct {
	ID      string        `json:"id"`
	State   microvm.State `json:"state"`
	Failure *struct {
		Reason microvm.FailureReason `json:"reason"`
	} `json:"failure,omitempty"`
}

type machineListBody struct {
	Items []machineBody `json:"items"`
}

type errorBody struct {
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
}

func TestLifecycleHTTPIntegration(t *testing.T) {
	runtime := newFakeRuntime()
	handler := newLifecycleHandler(runtime)

	created := postMachine(t, handler)
	if created.State != microvm.StateRunning {
		t.Fatalf("POST state = %q, want %q", created.State, microvm.StateRunning)
	}
	if len(runtime.starts) != 1 || runtime.starts[0].State != microvm.StateStarting {
		t.Fatalf("runtime Start() machines = %#v, want one starting machine", runtime.starts)
	}

	getRecorder := serve(handler, http.MethodGet, "/v1/vms/"+created.ID, "")
	if getRecorder.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want %d; body = %s", getRecorder.Code, http.StatusOK, getRecorder.Body.String())
	}
	got := decodeJSON[machineBody](t, getRecorder)
	if got.ID != created.ID || got.State != microvm.StateRunning {
		t.Errorf("GET machine = %#v, want ID %q in running state", got, created.ID)
	}

	deleteRecorder := serve(handler, http.MethodDelete, "/v1/vms/"+created.ID, "")
	if deleteRecorder.Code != http.StatusOK {
		t.Fatalf("DELETE status = %d, want %d; body = %s", deleteRecorder.Code, http.StatusOK, deleteRecorder.Body.String())
	}
	terminated := decodeJSON[machineBody](t, deleteRecorder)
	if terminated.State != microvm.StateTerminated {
		t.Errorf("DELETE state = %q, want %q", terminated.State, microvm.StateTerminated)
	}
	if len(runtime.stops) != 1 || runtime.stops[0].State != microvm.StateStopping {
		t.Fatalf("runtime Stop() machines = %#v, want one stopping machine", runtime.stops)
	}
}

func TestLifecycleHTTPIntegrationMarksFailedStart(t *testing.T) {
	runtime := newFakeRuntime()
	runtime.startErr = errors.New("private Firecracker socket failure")
	handler := newLifecycleHandler(runtime)

	postRecorder := serve(handler, http.MethodPost, "/v1/vms", machineRequestJSON)
	if postRecorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST status = %d, want %d; body = %s", postRecorder.Code, http.StatusServiceUnavailable, postRecorder.Body.String())
	}
	apiErr := decodeJSON[errorBody](t, postRecorder)
	if apiErr.Error.Code != "runtime_unavailable" {
		t.Errorf("POST error code = %q, want runtime_unavailable", apiErr.Error.Code)
	}
	if strings.Contains(postRecorder.Body.String(), "private Firecracker") {
		t.Errorf("POST body leaks runtime detail: %s", postRecorder.Body.String())
	}

	listRecorder := serve(handler, http.MethodGet, "/v1/vms", "")
	if listRecorder.Code != http.StatusOK {
		t.Fatalf("GET list status = %d, want %d", listRecorder.Code, http.StatusOK)
	}
	list := decodeJSON[machineListBody](t, listRecorder)
	if len(list.Items) != 1 || list.Items[0].State != microvm.StateFailed {
		t.Errorf("stored machines = %#v, want one failed machine", list.Items)
	}
	if len(list.Items) == 1 && (list.Items[0].Failure == nil || list.Items[0].Failure.Reason != microvm.FailureRuntimeStart) {
		t.Errorf("stored failure = %#v, want %q", list.Items[0].Failure, microvm.FailureRuntimeStart)
	}
}

func TestLifecycleHTTPIntegrationRetriesTermination(t *testing.T) {
	runtime := newFakeRuntime()
	runtime.stopErrors = []error{errors.New("process still alive"), nil}
	handler := newLifecycleHandler(runtime)
	created := postMachine(t, handler)

	firstDelete := serve(handler, http.MethodDelete, "/v1/vms/"+created.ID, "")
	if firstDelete.Code != http.StatusServiceUnavailable {
		t.Fatalf("first DELETE status = %d, want %d; body = %s", firstDelete.Code, http.StatusServiceUnavailable, firstDelete.Body.String())
	}
	apiErr := decodeJSON[errorBody](t, firstDelete)
	if apiErr.Error.Code != "runtime_unavailable" {
		t.Errorf("first DELETE error code = %q, want runtime_unavailable", apiErr.Error.Code)
	}
	if strings.Contains(firstDelete.Body.String(), "process still alive") {
		t.Errorf("first DELETE body leaks runtime detail: %s", firstDelete.Body.String())
	}

	getRecorder := serve(handler, http.MethodGet, "/v1/vms/"+created.ID, "")
	if getRecorder.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want %d; body = %s", getRecorder.Code, http.StatusOK, getRecorder.Body.String())
	}
	stopping := decodeJSON[machineBody](t, getRecorder)
	if stopping.State != microvm.StateStopping {
		t.Errorf("state after failed DELETE = %q, want %q", stopping.State, microvm.StateStopping)
	}

	secondDelete := serve(handler, http.MethodDelete, "/v1/vms/"+created.ID, "")
	if secondDelete.Code != http.StatusOK {
		t.Fatalf("second DELETE status = %d, want %d; body = %s", secondDelete.Code, http.StatusOK, secondDelete.Body.String())
	}
	terminated := decodeJSON[machineBody](t, secondDelete)
	if terminated.State != microvm.StateTerminated {
		t.Errorf("second DELETE state = %q, want %q", terminated.State, microvm.StateTerminated)
	}
	if len(runtime.stops) != 2 {
		t.Errorf("runtime Stop() calls = %d, want 2", len(runtime.stops))
	}
}

const machineRequestJSON = `{"profile":"test","vcpus":1,"memory_mib":128}`

func newLifecycleHandler(runtime microvm.Supervisor) http.Handler {
	store := microvm.NewMemoryStore()
	service := microvm.NewServiceWithSupervisor(store, runtime)
	return httpapi.NewHandler(service)
}

func postMachine(t *testing.T, handler http.Handler) machineBody {
	t.Helper()
	recorder := serve(handler, http.MethodPost, "/v1/vms", machineRequestJSON)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("POST status = %d, want %d; body = %s", recorder.Code, http.StatusAccepted, recorder.Body.String())
	}
	return decodeJSON[machineBody](t, recorder)
}

func serve(handler http.Handler, method, path, body string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	handler.ServeHTTP(recorder, request)
	return recorder
}

func decodeJSON[T any](t *testing.T, recorder *httptest.ResponseRecorder) T {
	t.Helper()
	var body T
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response JSON: %v; body = %s", err, recorder.Body.String())
	}
	return body
}
