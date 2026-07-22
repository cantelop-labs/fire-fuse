package network

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestForwardingManagerApplyAndRemove(t *testing.T) {
	runner := &scriptedRunner{}
	manager, err := newForwardingManager("/usr/sbin/iptables", runner.run)
	if err != nil {
		t.Fatalf("newForwardingManager() error = %v", err)
	}

	if err := manager.Apply(context.Background(), "ff0123456789abc", forwardingTestAllocation()); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if err := manager.Remove(context.Background(), "ff0123456789abc", forwardingTestAllocation()); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}

	want := []commandCall{
		iptablesCall("-A", "filter", "FORWARD", "-m", "comment", "--comment", "fire-fuse:ff0123456789abc", "-i", "ff0123456789abc", "-s", "172.16.0.2/32", "-j", "ACCEPT"),
		iptablesCall("-A", "filter", "FORWARD", "-m", "comment", "--comment", "fire-fuse:ff0123456789abc", "-o", "ff0123456789abc", "-d", "172.16.0.2/32", "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"),
		iptablesCall("-A", "nat", "POSTROUTING", "-m", "comment", "--comment", "fire-fuse:ff0123456789abc", "-s", "172.16.0.2/32", "-j", "MASQUERADE"),
		iptablesCall("-D", "nat", "POSTROUTING", "-m", "comment", "--comment", "fire-fuse:ff0123456789abc", "-s", "172.16.0.2/32", "-j", "MASQUERADE"),
		iptablesCall("-D", "filter", "FORWARD", "-m", "comment", "--comment", "fire-fuse:ff0123456789abc", "-o", "ff0123456789abc", "-d", "172.16.0.2/32", "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"),
		iptablesCall("-D", "filter", "FORWARD", "-m", "comment", "--comment", "fire-fuse:ff0123456789abc", "-i", "ff0123456789abc", "-s", "172.16.0.2/32", "-j", "ACCEPT"),
	}
	if !reflect.DeepEqual(runner.calls, want) {
		t.Errorf("commands = %#v, want %#v", runner.calls, want)
	}
}

func TestForwardingManagerListsOnlyOwnedRules(t *testing.T) {
	manager, err := newForwardingManager("/usr/sbin/iptables", (&scriptedRunner{}).run)
	if err != nil {
		t.Fatalf("newForwardingManager() error = %v", err)
	}
	var calls int
	manager.list = func(_ context.Context, name string, args ...string) (string, error) {
		calls++
		if name != "/usr/sbin/iptables" {
			t.Errorf("binary = %q, want /usr/sbin/iptables", name)
		}
		switch calls {
		case 1:
			wantArgs := []string{"--wait", "5", "-t", "filter", "-S", "FORWARD"}
			if !reflect.DeepEqual(args, wantArgs) {
				t.Errorf("filter args = %v, want %v", args, wantArgs)
			}
			return `-A FORWARD -m comment --comment "fire-fuse:ff0123456789abc" -j ACCEPT
-A FORWARD -m comment --comment unrelated -j ACCEPT`, nil
		case 2:
			wantArgs := []string{"--wait", "5", "-t", "nat", "-S", "POSTROUTING"}
			if !reflect.DeepEqual(args, wantArgs) {
				t.Errorf("NAT args = %v, want %v", args, wantArgs)
			}
			return `-A POSTROUTING -m comment --comment fire-fuse:ffabcdef0123456 -j MASQUERADE`, nil
		default:
			t.Fatalf("unexpected list call %d with args %v", calls, args)
			return "", nil
		}
	}

	rules, err := manager.ListOwnedRules(context.Background())
	if err != nil {
		t.Fatalf("ListOwnedRules() error = %v", err)
	}
	want := []OwnedFirewallRule{
		{Table: "filter", Chain: "FORWARD", Comment: "fire-fuse:ff0123456789abc"},
		{Table: "nat", Chain: "POSTROUTING", Comment: "fire-fuse:ffabcdef0123456"},
	}
	if !reflect.DeepEqual(rules, want) {
		t.Errorf("rules = %#v, want %#v", rules, want)
	}
}

func TestForwardingManagerReportsInventoryFailure(t *testing.T) {
	wantErr := errors.New("inventory failed")
	manager, err := newForwardingManager("/usr/sbin/iptables", (&scriptedRunner{}).run)
	if err != nil {
		t.Fatalf("newForwardingManager() error = %v", err)
	}
	manager.list = func(context.Context, string, ...string) (string, error) {
		return "", wantErr
	}
	if _, err := manager.ListOwnedRules(context.Background()); !errors.Is(err, wantErr) {
		t.Fatalf("ListOwnedRules() error = %v, want inventory failure", err)
	}
}

func TestForwardingManagerRollsBackPartialApply(t *testing.T) {
	wantErr := errors.New("rule rejected")
	runner := &scriptedRunner{errors: []error{nil, wantErr, nil}}
	manager, err := newForwardingManager("/usr/sbin/iptables", runner.run)
	if err != nil {
		t.Fatalf("newForwardingManager() error = %v", err)
	}

	err = manager.Apply(context.Background(), "ff0123456789abc", forwardingTestAllocation())
	if !errors.Is(err, wantErr) {
		t.Fatalf("Apply() error = %v, want rule error", err)
	}
	if len(runner.calls) != 3 || runner.calls[2].args[4] != "-D" {
		t.Errorf("rollback commands = %#v, want one delete", runner.calls)
	}
}

func TestForwardingManagerReportsRollbackFailure(t *testing.T) {
	applyErr := errors.New("rule rejected")
	rollbackErr := errors.New("rollback rejected")
	runner := &scriptedRunner{errors: []error{nil, applyErr, rollbackErr}}
	manager, err := newForwardingManager("/usr/sbin/iptables", runner.run)
	if err != nil {
		t.Fatalf("newForwardingManager() error = %v", err)
	}

	err = manager.Apply(context.Background(), "ff0123456789abc", forwardingTestAllocation())
	if !errors.Is(err, applyErr) || !errors.Is(err, rollbackErr) {
		t.Fatalf("Apply() error = %v, want apply and rollback errors", err)
	}
}

func TestForwardingManagerRollbackSurvivesRequestCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	run := func(commandCtx context.Context, _ string, _ ...string) error {
		calls++
		switch calls {
		case 1:
			return nil
		case 2:
			cancel()
			return context.Canceled
		case 3:
			if err := commandCtx.Err(); err != nil {
				t.Errorf("rollback context error = %v, want active cleanup context", err)
			}
			return nil
		default:
			t.Fatalf("unexpected command call %d", calls)
			return nil
		}
	}
	manager, err := newForwardingManager("/usr/sbin/iptables", run)
	if err != nil {
		t.Fatalf("newForwardingManager() error = %v", err)
	}

	if err := manager.Apply(ctx, "ff0123456789abc", forwardingTestAllocation()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Apply() error = %v, want context.Canceled", err)
	}
	if calls != 3 {
		t.Errorf("command calls = %d, want 3", calls)
	}
}

func TestForwardingManagerRemoveIsIdempotent(t *testing.T) {
	runner := &scriptedRunner{errors: []error{ErrFirewallRuleNotFound, ErrFirewallRuleNotFound, ErrFirewallRuleNotFound}}
	manager, err := newForwardingManager("/usr/sbin/iptables", runner.run)
	if err != nil {
		t.Fatalf("newForwardingManager() error = %v", err)
	}
	if err := manager.Remove(context.Background(), "ff0123456789abc", forwardingTestAllocation()); err != nil {
		t.Fatalf("Remove() error = %v, want nil", err)
	}
}

func TestForwardingManagerValidatesInput(t *testing.T) {
	if _, err := NewForwardingManager("iptables"); !errors.Is(err, ErrInvalidForwardingConfig) {
		t.Fatalf("NewForwardingManager() error = %v, want ErrInvalidForwardingConfig", err)
	}
	runner := &scriptedRunner{}
	manager, err := newForwardingManager("/usr/sbin/iptables", runner.run)
	if err != nil {
		t.Fatalf("newForwardingManager() error = %v", err)
	}
	if err := manager.Apply(context.Background(), "tap/name", forwardingTestAllocation()); !errors.Is(err, ErrInvalidForwardingConfig) {
		t.Fatalf("Apply() error = %v, want ErrInvalidForwardingConfig", err)
	}
	if err := manager.Apply(context.Background(), "tap0", forwardingTestAllocation()); !errors.Is(err, ErrInvalidForwardingConfig) {
		t.Fatalf("Apply() unmanaged TAP error = %v, want ErrInvalidForwardingConfig", err)
	}
	if err := manager.Apply(context.Background(), "ff0123456789abc", Allocation{}); !errors.Is(err, ErrInvalidAllocation) {
		t.Fatalf("Apply() allocation error = %v, want ErrInvalidAllocation", err)
	}
	if len(runner.calls) != 0 {
		t.Errorf("commands = %#v, want none", runner.calls)
	}
}

func TestRunIPTablesCommandClassifiesMissingRule(t *testing.T) {
	err := runIPTablesCommand(
		context.Background(),
		"/bin/sh",
		"-c",
		"echo 'iptables: Bad rule (does a matching rule exist in that chain?).' >&2; exit 1",
	)
	if !errors.Is(err, ErrFirewallRuleNotFound) {
		t.Fatalf("runIPTablesCommand() error = %v, want ErrFirewallRuleNotFound", err)
	}
}

func iptablesCall(operation, table, chain string, args ...string) commandCall {
	commandArgs := []string{"--wait", "5", "-t", table, operation, chain}
	commandArgs = append(commandArgs, args...)
	return commandCall{name: "/usr/sbin/iptables", args: commandArgs}
}

func forwardingTestAllocation() Allocation {
	allocator, err := NewAddressAllocator("172.16.0.0/30")
	if err != nil {
		panic(err)
	}
	allocation, err := allocator.Allocate("vm-test")
	if err != nil {
		panic(err)
	}
	return allocation
}
