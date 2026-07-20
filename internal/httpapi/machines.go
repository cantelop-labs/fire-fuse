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
	ID        string        `json:"id"`
	Profile   string        `json:"profile"`
	VCPUs     int           `json:"vcpus"`
	MemoryMiB int           `json:"memory_mib"`
	State     microvm.State `json:"state"`
	CreatedAt time.Time     `json:"created_at"`
	UpdatedAt time.Time     `json:"updated_at"`
}

func createMachine(creator Creator) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		request, err := decodeCreateMachineRequest(w, r)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}

		machine, err := creator.Create(microvm.CreateSpec{
			Profile:   request.Profile,
			VCPUs:     request.VCPUs,
			MemoryMiB: request.MemoryMiB,
		})
		if errors.Is(err, microvm.ErrInvalidSpec) {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "could not create microVM")
			return
		}

		writeJSON(w, http.StatusAccepted, newMachineResponse(machine))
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
	return machineResponse{
		ID:        machine.ID,
		Profile:   machine.Profile,
		VCPUs:     machine.VCPUs,
		MemoryMiB: machine.MemoryMiB,
		State:     machine.State,
		CreatedAt: machine.CreatedAt,
		UpdatedAt: machine.UpdatedAt,
	}
}
