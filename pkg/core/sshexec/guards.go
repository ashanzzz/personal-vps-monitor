package sshexec

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ashanzzz/personal-vps-monitor/pkg/providers"
)

// ErrResidentialMultiEgressProtected indicates a destructive single-inbound operation was blocked on a multi-egress residential gateway.
var ErrResidentialMultiEgressProtected = errors.New("refusing single-inbound mutation on multi-egress residential gateway")

// IsResidentialInstance matches LazyCat's authoritative residential gateway classification on instance metadata.
func IsResidentialInstance(inst *providers.Instance) bool {
	if inst == nil {
		return false
	}
	combined := strings.ToLower(strings.TrimSpace(inst.Package + " " + inst.Plan))
	if strings.Contains(combined, "premium") {
		return false
	}
	if strings.Contains(combined, "global") || strings.Contains(combined, "residential") || strings.Contains(combined, "家宽") {
		return true
	}
	nameCat := strings.ToLower(strings.TrimSpace(inst.Category + " " + inst.Name))
	return strings.Contains(nameCat, "全球家宽") || strings.Contains(nameCat, "residential") || strings.Contains(nameCat, "global")
}

// checkMultiEgressGuard prevents single-inbound deployment or mutation on multi-egress residential gateways.
func checkMultiEgressGuard(ctx context.Context, inst *providers.Instance) error {
	if IsResidentialInstance(inst) {
		return fmt.Errorf("%w: instance %s (%s)", ErrResidentialMultiEgressProtected, inst.ID, inst.Name)
	}
	if inst == nil || strings.TrimSpace(inst.ID) == "" {
		return nil
	}
	res, err := ExecuteCommand(ctx, inst, "[ -f /opt/lazycat-multi-egress/config.json ] && echo MULTI_EGRESS || echo OK", 8*time.Second)
	if err == nil && res != nil && strings.Contains(res.Stdout, "MULTI_EGRESS") {
		return fmt.Errorf("%w: detected /opt/lazycat-multi-egress/config.json on %s", ErrResidentialMultiEgressProtected, inst.ID)
	}
	return nil
}
