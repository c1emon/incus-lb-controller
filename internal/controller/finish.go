package controller

import (
	"context"
	"fmt"
	"net/netip"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/c1emon/incus-lb-controller/internal/protection"
	core "k8s.io/api/core/v1"
)

// Only a complete, current inventory can authorize a positive checkpoint.
// In particular, an Incus response does not prove that another subject
// has not acquired a dispute since dispatch.
func (r *reconcileView) progressInventory(ctx context.Context, addresses ...netip.Addr) (claimSet, error) {
	cs, _, err := r.progressView(ctx, addresses...)
	return cs, err
}

func (r *reconcileView) progressView(ctx context.Context, addresses ...netip.Addr) (claimSet, []core.Service, error) {
	if r.incompleteView || r.inventoryErr != nil {
		return nil, nil, incus.ErrUncertain
	}
	cs, services, _, err := r.currentInventory(ctx, terminalKey{})
	if err != nil {
		return nil, nil, err
	}
	for _, ip := range addresses {
		if r.unresolved(ip) {
			return nil, nil, fmt.Errorf("%w: pending operation on %s", incus.ErrUncertain, ip)
		}
	}
	return cs, services, nil
}

// authorizeFinish is the last gate before acknowledging release or dropping a
// finalizer. The caller supplies the result of its own post-write inventory.
// A completed release uses only its durable receipt and never runs this again.
func (r *reconcileView) authorizeFinish(ctx context.Context, s operationSubject, clean bool, addresses ...netip.Addr) error {
	if _, err := r.progressInventory(ctx, addresses...); err != nil {
		return err
	}
	valid := s.object().GetUID() != ""
	if c := s.claim; c != nil {
		valid = valid && r.scope(c) && len(c.Finalizers) > 0 &&
			(c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete && c.DeletionTimestamp != nil ||
				r.identified(c) && releaseStarted(c))
	} else {
		valid = valid && s.binding.UID == string(s.service.UID) && s.binding.Version == lbapi.ProtectionVersion
	}
	f := protection.Facts{
		Subject: protection.Seen(valid), Inventory: protection.Present,
		Pending: protection.Seen(len(s.records()) > 0), Postconditions: protection.Seen(clean),
	}
	if d := f.Decide(protection.Finish); !d.Allowed() {
		return fmt.Errorf("%w: cannot finish %s: %s", incus.ErrUncertain, s.object().GetUID(), d.Missing)
	}
	return nil
}
