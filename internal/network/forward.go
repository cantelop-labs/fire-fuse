package network

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	firewallRollbackTimeout = 5 * time.Second
	firewallCommentPrefix   = "fire-fuse:"
)

var (
	ErrInvalidForwardingConfig = errors.New("invalid forwarding manager configuration")
	ErrFirewallRuleNotFound    = errors.New("firewall rule not found")
	iptablesCommentPattern     = regexp.MustCompile(`(^|[[:space:]])--comment[[:space:]]+("([^"]*)"|'([^']*)'|([^[:space:]]+))`)
)

// OwnedFirewallRule identifies a rule carrying a fire-fuse ownership comment.
type OwnedFirewallRule struct {
	Table   string
	Chain   string
	Comment string
}

type firewallRule struct {
	table string
	chain string
	args  []string
}

// ForwardingManager owns per-VM forwarding and source-NAT firewall rules.
type ForwardingManager struct {
	iptablesBin string
	run         commandRunner
	list        func(context.Context, string, ...string) (string, error)
}

// NewForwardingManager constructs a production iptables forwarding manager.
func NewForwardingManager(iptablesBin string) (*ForwardingManager, error) {
	return newForwardingManager(iptablesBin, runIPTablesCommand)
}

func newForwardingManager(iptablesBin string, run commandRunner) (*ForwardingManager, error) {
	if !filepath.IsAbs(iptablesBin) || filepath.Clean(iptablesBin) != iptablesBin || iptablesBin == string(filepath.Separator) {
		return nil, fmt.Errorf("%w: iptables binary must be a clean absolute file path", ErrInvalidForwardingConfig)
	}
	if run == nil {
		return nil, fmt.Errorf("%w: command runner is required", ErrInvalidForwardingConfig)
	}
	return &ForwardingManager{iptablesBin: iptablesBin, run: run, list: runCommandOutput}, nil
}

// ListOwnedRules inventories fire-fuse-tagged rules without mutating them.
func (m *ForwardingManager) ListOwnedRules(ctx context.Context) ([]OwnedFirewallRule, error) {
	chains := []struct {
		table string
		chain string
	}{
		{table: "filter", chain: "FORWARD"},
		{table: "nat", chain: "POSTROUTING"},
	}

	var owned []OwnedFirewallRule
	for _, chain := range chains {
		output, err := m.list(ctx, m.iptablesBin, "--wait", "5", "-t", chain.table, "-S", chain.chain)
		if err != nil {
			return nil, fmt.Errorf("list %s/%s firewall rules: %w", chain.table, chain.chain, err)
		}
		for _, line := range strings.Split(output, "\n") {
			comment, exists := parseIPTablesComment(line)
			if !exists || !strings.HasPrefix(comment, firewallCommentPrefix) {
				continue
			}
			owned = append(owned, OwnedFirewallRule{
				Table:   chain.table,
				Chain:   chain.chain,
				Comment: comment,
			})
		}
	}
	return owned, nil
}

// Apply allows one guest to initiate forwarded connections and masquerades its source address.
func (m *ForwardingManager) Apply(ctx context.Context, tapName string, allocation Allocation) error {
	rules, err := forwardingRules(tapName, allocation)
	if err != nil {
		return err
	}

	applied := make([]firewallRule, 0, len(rules))
	for _, rule := range rules {
		if err := m.runRule(ctx, "-A", rule); err != nil {
			rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), firewallRollbackTimeout)
			defer cancel()
			return errors.Join(
				fmt.Errorf("add forwarding rule: %w", err),
				m.removeRules(rollbackCtx, reverseRules(applied)),
			)
		}
		applied = append(applied, rule)
	}
	return nil
}

// Remove deletes one guest's exact rules. Rules already absent are successful.
func (m *ForwardingManager) Remove(ctx context.Context, tapName string, allocation Allocation) error {
	rules, err := forwardingRules(tapName, allocation)
	if err != nil {
		return err
	}
	return m.removeRules(ctx, reverseRules(rules))
}

func (m *ForwardingManager) removeRules(ctx context.Context, rules []firewallRule) error {
	var removeErrors []error
	for _, rule := range rules {
		if err := m.runRule(ctx, "-D", rule); err != nil && !errors.Is(err, ErrFirewallRuleNotFound) {
			removeErrors = append(removeErrors, fmt.Errorf("delete forwarding rule: %w", err))
		}
	}
	return errors.Join(removeErrors...)
}

func (m *ForwardingManager) runRule(ctx context.Context, operation string, rule firewallRule) error {
	args := []string{"--wait", "5", "-t", rule.table, operation, rule.chain}
	args = append(args, rule.args...)
	return m.run(ctx, m.iptablesBin, args...)
}

func forwardingRules(tapName string, allocation Allocation) ([]firewallRule, error) {
	if !IsManagedTAPName(tapName) {
		return nil, fmt.Errorf("%w: invalid TAP name %q", ErrInvalidForwardingConfig, tapName)
	}
	if err := validateAllocation(allocation); err != nil {
		return nil, err
	}
	guestSource := allocation.GuestIP.String() + "/32"
	comment := []string{"-m", "comment", "--comment", firewallOwnershipComment(tapName)}
	return []firewallRule{
		{table: "filter", chain: "FORWARD", args: appendRuleArgs(comment, "-i", tapName, "-s", guestSource, "-j", "ACCEPT")},
		{table: "filter", chain: "FORWARD", args: appendRuleArgs(comment,
			"-o", tapName, "-d", guestSource,
			"-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT",
		)},
		{table: "nat", chain: "POSTROUTING", args: appendRuleArgs(comment, "-s", guestSource, "-j", "MASQUERADE")},
	}, nil
}

func firewallOwnershipComment(tapName string) string {
	return firewallCommentPrefix + tapName
}

// FirewallOwnershipComment returns the exact comment used for one managed TAP.
func FirewallOwnershipComment(tapName string) string {
	return firewallOwnershipComment(tapName)
}

func parseIPTablesComment(line string) (string, bool) {
	match := iptablesCommentPattern.FindStringSubmatch(line)
	if match == nil {
		return "", false
	}
	for _, index := range []int{3, 4, 5} {
		if match[index] != "" {
			return match[index], true
		}
	}
	return "", true
}

func appendRuleArgs(prefix []string, args ...string) []string {
	combined := make([]string, 0, len(prefix)+len(args))
	combined = append(combined, prefix...)
	return append(combined, args...)
}

func reverseRules(rules []firewallRule) []firewallRule {
	reversed := make([]firewallRule, len(rules))
	for index := range rules {
		reversed[len(rules)-1-index] = rules[index]
	}
	return reversed
}

func runIPTablesCommand(ctx context.Context, name string, args ...string) error {
	err := runCommand(ctx, name, args...)
	if err != nil && (strings.Contains(err.Error(), "Bad rule") || strings.Contains(err.Error(), "does a matching rule exist")) {
		return errors.Join(ErrFirewallRuleNotFound, err)
	}
	return err
}
