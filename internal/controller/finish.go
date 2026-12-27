package controller

import (
	"context"
	"fmt"
	"net/netip"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/c1emon/incus-lb-controller/internal/protection"
)

// Only a complete, current inventory can authorize a positive checkpoint.
// In particular, an Incus response does not prove that another subject
// has not acquired a dispute since dispatch.
func (r *reconcileView) progressInventory(ctx context.Context, addresses ...netip.Addr) (claimSet, error) {
	if r.incompleteView || r.inventoryErr != nil {
		return nil, incus.ErrUncertain
	}
	if r.CheckAdmission != nil {
		if err := r.CheckAdmission(ctx); err != nil {
			return nil, err
		}
	}
	cs, _, current, err := r.currentInventory(ctx)
	if err != nil {
		return nil, err
	}
	for _, ip := range addresses {
		if r.unresolved(ip) || len(current[ip]) != 0 {
			return nil, fmt.Errorf("%w: pending operation on %s", incus.ErrUncertain, ip)
		}
	}
	return cs, nil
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
