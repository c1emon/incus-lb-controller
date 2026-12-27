package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var errNoSubject = errors.New("orphan VIP requires verification: no protected original Service")

func (c *reconcileView) disableUnboundReservations(ctx context.Context, s *corev1.Service) (bool, error) {
	leaving := !s.DeletionTimestamp.IsZero() || !Managed(s, c.WatchNamespaces)
	owner := c.serviceOwner(s)
	if owner.DeploymentUID == "" || owner.Namespace == "" || owner.Name == "" || owner.UID == "" {
		return false, errors.New("missing reservation scope")
	}
	store := c.storeFor(s)
	p := newReconcilePass(c, store, s, nil)
	owned, err := store.inventory(ctx)
	if err != nil {
		err = fmt.Errorf("list Service reservations: %w", err)
	}
	p.unrecorded = owned
	if leaving {
		for _, addr := range owned {
			if c.allowedAddress(addr) {
				c.metrics.setCleanup(store.reservation(addr), orphanCleanup, true)
			}
		}
	}
	var found bool
	for addr := range p.shutdownTargets(err != nil) {
		if !c.allowedAddress(addr) {
			err = errors.Join(err, fmt.Errorf("VIP %s outside allowedVIPCIDRs", addr))
			continue
		}
		closed, closeErr := p.disableTarget(ctx, addressFamily(addr), addr)
		err = errors.Join(err, closeErr)
		if closed {
			found = true
			c.metrics.setCleanup(store.reservation(addr), orphanCleanup, leaving)
		}
	}
	if !leaving && c.classify(s).hasParkedFamily() {
		err = errors.Join(err, p.withdrawParked(ctx))
	}
	return found, err
}

func (c *reconcileView) collectReservations(ctx context.Context) error {
	if c.DeploymentUID == "" {
		return errors.New("missing deployment scope")
	}
	reservations, err := c.Store.Reservations(ctx, c.DeploymentUID)
	if err != nil {
		return err
	}
	var result error
	known := true
	remaining := c.metrics.pendingClaims()
	for _, res := range reservations {
		o := res.Owner
		if o.UID == "" && o.DeploymentUID == c.DeploymentUID && c.allowedAddress(res.VIP) {
			_, e := c.safeSnapshot(ctx, res.VIP)
			result = errors.Join(result, e)
			continue
		}
		if o.DeploymentUID != c.DeploymentUID || !c.WatchNamespaces.Contains(o.Namespace) ||
			len(validation.IsDNS1123Label(o.Namespace)) != 0 || len(validation.IsDNS1123Label(o.Name)) != 0 ||
			o.UID == "" || !c.allowedAddress(res.VIP) {
			continue
		}
		c.metrics.observedOwned(res)
		delete(remaining, res)
		classified, err := c.recoverReservation(ctx, res)
		known = known && classified
		if err != nil {
			result = errors.Join(result, fmt.Errorf("recover reservation %s: %w", res.VIP, err))
		}
	}
	// A filtered reservation inventory can omit incomplete or legacy markers.
	// Confirm ambiguous deletions and reassignments before withdrawing a claim.
	for res := range remaining {
		if c.unresolved(res.VIP) {
			known = false
			result = errors.Join(result, incus.ErrUncertain)
			continue
		}
		owned, err := c.Store.OwnsReservation(ctx, res)
		if err != nil {
			known = false
			result = errors.Join(result, fmt.Errorf("check pending reservation %s: %w", res.VIP, err))
		} else if owned {
			c.metrics.observedOwned(res)
		} else {
			c.metrics.released(res)
		}
	}
	if known {
		c.metrics.completeScan()
	}
	return result
}

// The boolean reports whether this reservation's disposition is known, even
// when the subsequent mutation fails and leaves confirmed work pending.
func (c *reconcileView) recoverReservation(ctx context.Context, res incus.Reservation) (bool, error) {
	var s corev1.Service
	key := client.ObjectKey{Namespace: res.Owner.Namespace, Name: res.Owner.Name}
	// A finalizer defers the cleanup decision to the Service pass. Only its
	// binding classification can supersede a previously confirmed exit claim.
	var cached corev1.Service
	if err := c.Client.Get(ctx, key, &cached); err == nil && string(cached.UID) == res.Owner.UID && slices.Contains(cached.Finalizers, lbapi.ServiceFinalizer) {
		return true, nil
	}
	err := c.Reader.Get(ctx, key, &s)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	if err == nil && (s.UID == "" || client.ObjectKeyFromObject(&s) != key) {
		return false, errors.New("incomplete Service ownership response")
	}
	if err == nil && string(s.UID) == res.Owner.UID {
		_, marked := s.Annotations[lbapi.BindingAnnotation]
		if marked || slices.Contains(s.Finalizers, lbapi.ServiceFinalizer) {
			return true, nil
		}
		input := c.classify(&s)
		f := addressFamily(res.VIP)
		switch input.action(f) {
		case parkFamily, closeFamily:
			c.metrics.setCleanup(res, slotCleanup, false)
			return true, c.stop(ctx, res)
		case reconcileFamily, maintainCurrent:
			// Neither a lost binding nor a disputed status commit proves
			// that an older owned listener has finished its handoff.
			if published := publicationRecords(&s)[f]; published.IsValid() {
				if !c.allowedAddress(published) {
					return false, errOwnership
				}
				if err := c.verifyRecovered(ctx, &s, published); err != nil {
					return false, err
				}
			}
			if confirmedPublication(&s, res.VIP) {
				// The Service pass can reconstruct this lost metadata checkpoint.
				c.metrics.setCleanup(res, slotCleanup, false)
				return true, nil
			}
			if input.request[f] == res.VIP {
				// A request alone cannot keep uncommitted forwarding active.
				// Retain the reservation for a fresh Service checkpoint.
				c.metrics.setCleanup(res, slotCleanup, false)
				return true, c.stop(ctx, res)
			}
		}
	}
	// A listing is only a hint. Never attach cleanup to a replacement UID.
	c.metrics.setCleanup(res, orphanCleanup, true)
	snap, readErr := c.Store.ReadVIP(ctx, c.DeploymentUID, res.VIP)
	if readErr != nil && !errors.Is(readErr, incus.ErrConflict) {
		return false, readErr
	}
	if !snap.Exists || snap.Owner != res.Owner || readErr != nil {
		if c.unresolved(res.VIP) {
			return true, incus.ErrUncertain
		}
		c.metrics.released(res)
		return true, nil
	}
	if !snap.RulesKnown {
		return false, errOwnership
	}
	if err != nil || c.serviceOwner(&s) != res.Owner || s.DeletionTimestamp != nil {
		return true, errors.Join(errNoSubject, c.reduce(ctx, snap, nil))
	}
	if e := c.checkOthers(ctx, snap, ""); e != nil {
		return true, errors.Join(e, c.reduce(ctx, snap, nil))
	}
	// Restore a non-published slot and Finalizer first. The next Service
	// pass rechecks intent and inventory before any destructive change.
	b := c.newBinding(&s)
	b.InventoryPending = true
	b.Families[addressFamily(res.VIP)] = &familyBinding{Candidate: res.VIP, PreexistingIngress: hasIngress(&s, res.VIP)}
	run := newReconcilePass(c, c.storeFor(&s), &s, b)
	if _, e := run.saveBinding(ctx); e != nil {
		return true, errors.Join(e, c.reduce(ctx, snap, nil))
	}
	return true, c.stop(ctx, res)
}
