package main

import (
	"testing"

	"github.com/stepandel/fire-fuse/internal/microvm"
)

func TestRejectUnrecoveredRuntimes(t *testing.T) {
	tests := []struct {
		name    string
		machine microvm.Machine
		wantErr bool
	}{
		{
			name:    "no runtime ownership",
			machine: microvm.Machine{ID: "vm-clean", State: microvm.StateStarting},
		},
		{
			name: "runtime ownership requires recovery",
			machine: microvm.Machine{
				ID:      "vm-owned",
				State:   microvm.StateFailed,
				Runtime: microvm.RuntimeOwnership{JailPrepared: true},
				Failure: microvm.Failure{Reason: microvm.FailureRuntimeStart},
			},
			wantErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := microvm.NewMemoryStore()
			if err := store.Create(test.machine); err != nil {
				t.Fatalf("Create() error = %v", err)
			}
			if err := rejectUnrecoveredRuntimes(store); (err != nil) != test.wantErr {
				t.Fatalf("rejectUnrecoveredRuntimes() error = %v, wantErr %t", err, test.wantErr)
			}
		})
	}
}
