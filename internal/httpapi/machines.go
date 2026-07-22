package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/stepandel/fire-fuse/internal/microvm"
)

const maxRequestBodyBytes = 1 << 20

type createMachineRequest struct {
	Profile   string `json:"profile"`
	VCPUs     int    `json:"vcpus"`
	MemoryMiB int    `json:"memory_mib"`
}

type machineResponse struct {
	ID        string           `json:"id"`
	Profile   string           `json:"profile"`
	VCPUs     int              `json:"vcpus"`
	MemoryMiB int              `json:"memory_mib"`
	State     microvm.State    `json:"state"`
	Network   *networkResponse `json:"network,omitempty"`
	Failure   *failureResponse `json:"failure,omitempty"`
	CreatedAt time.Time        `json:"created_at"`
	UpdatedAt time.Time        `json:"updated_at"`
}

type networkResponse struct {
	GuestIP   string `json:"guest_ip"`
	GatewayIP string `json:"gateway_ip"`
	Subnet    string `json:"subnet"`
	GuestMAC  string `json:"guest_mac"`
}

type failureResponse struct {
	Reason      microvm.FailureReason `json:"reason"`
	RuntimeExit *runtimeExitResponse  `json:"runtime_exit,omitempty"`
}

type runtimeExitResponse struct {
	PID      int    `json:"pid"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Signal   string `json:"signal,omitempty"`
}

type machineListResponse struct {
	Items []machineResponse `json:"items"`
}

func createMachine(creator Creator) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		request, err := decodeCreateMachineRequest(w, r)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}

		machine, err := creator.CreateAndStart(r.Context(), microvm.CreateSpec{
			Profile:   request.Profile,
			VCPUs:     request.VCPUs,
			MemoryMiB: request.MemoryMiB,
		})
		if errors.Is(err, microvm.ErrStateStore) {
			writeError(w, http.StatusInternalServerError, "internal_error", "could not persist microVM state")
			return
		}
		if errors.Is(err, microvm.ErrInvalidSpec) {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if errors.Is(err, microvm.ErrUnknownProfile) {
			writeError(w, http.StatusBadRequest, "unknown_profile", "requested microVM profile does not exist")
			return
		}
		if errors.Is(err, microvm.ErrAdmissionLimit) {
			writeError(w, http.StatusTooManyRequests, "admission_limit", "host admission limits would be exceeded")
			return
		}
		if errors.Is(err, microvm.ErrRuntimeUnavailable) || errors.Is(err, microvm.ErrSupervisorUnavailable) {
			writeError(w, http.StatusServiceUnavailable, "runtime_unavailable", "microVM runtime could not be started")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "could not create microVM")
			return
		}

		writeJSON(w, http.StatusAccepted, newMachineResponse(machine))
	}
}

func listMachines(reader Reader) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		machines, err := reader.List()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "could not list microVMs")
			return
		}
		items := make([]machineResponse, len(machines))
		for i, machine := range machines {
			items[i] = newMachineResponse(machine)
		}

		writeJSON(w, http.StatusOK, machineListResponse{Items: items})
	}
}

func getMachine(reader Reader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine, err := reader.Get(r.PathValue("id"))
		if errors.Is(err, microvm.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "microVM not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "could not retrieve microVM")
			return
		}

		writeJSON(w, http.StatusOK, newMachineResponse(machine))
	}
}

func terminateMachine(terminator Terminator) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine, err := terminator.Terminate(r.Context(), r.PathValue("id"))
		if errors.Is(err, microvm.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "microVM not found")
			return
		}
		if errors.Is(err, microvm.ErrInvalidTransition) {
			writeError(w, http.StatusConflict, "invalid_state", "microVM cannot be terminated from its current state")
			return
		}
		if errors.Is(err, microvm.ErrRuntimeUnavailable) {
			writeError(w, http.StatusServiceUnavailable, "runtime_unavailable", "microVM runtime could not be stopped")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "could not terminate microVM")
			return
		}

		writeJSON(w, http.StatusOK, newMachineResponse(machine))
	}
}

func decodeCreateMachineRequest(w http.ResponseWriter, r *http.Request) (createMachineRequest, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()

	var request createMachineRequest
	if err := decoder.Decode(&request); err != nil {
		return createMachineRequest{}, fmt.Errorf("decode JSON body: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return createMachineRequest{}, errors.New("request body must contain exactly one JSON object")
	}

	return request, nil
}

func newMachineResponse(machine microvm.Machine) machineResponse {
	response := machineResponse{
		ID:        machine.ID,
		Profile:   machine.Profile,
		VCPUs:     machine.VCPUs,
		MemoryMiB: machine.MemoryMiB,
		State:     machine.State,
		CreatedAt: machine.CreatedAt,
		UpdatedAt: machine.UpdatedAt,
	}
	if machine.Network != (microvm.NetworkAssignment{}) {
		response.Network = &networkResponse{
			GuestIP:   machine.Network.GuestIP,
			GatewayIP: machine.Network.GatewayIP,
			Subnet:    machine.Network.Subnet,
			GuestMAC:  machine.Network.GuestMAC,
		}
	}
	if machine.Failure.Reason == "" {
		return response
	}

	response.Failure = &failureResponse{Reason: machine.Failure.Reason}
	if machine.Failure.RuntimeExit.PID == 0 {
		return response
	}
	exit := machine.Failure.RuntimeExit
	exitResponse := &runtimeExitResponse{PID: exit.PID, Signal: exit.Signal}
	if exit.Signal == "" {
		exitResponse.ExitCode = &exit.ExitCode
	}
	response.Failure.RuntimeExit = exitResponse
	return response
}
