package controller

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (c *Reconciler) disableUnboundReservations(ctx context.Context, s *corev1.Service) (bool, error) {
	leaving := !s.DeletionTimestamp.IsZero() || !Managed(s, c.WatchNamespaces)
	owner := c.serviceOwner(s)
	if owner.DeploymentUID == "" || owner.Namespace == "" || owner.Name == "" || owner.UID == "" {
		return false, errors.New("missing reservation scope")
	}
	reservations, err := c.Store.Reservations(ctx, owner.DeploymentUID)
	var result error
	var found bool
	if err != nil {
		result = fmt.Errorf("list Service reservations: %w", err)
	}
	// Status and the current request supply lookup addresses, never ownership.
	// An inventory failure must not leave a known, verifiable listener open.
	targets := make(map[netip.Addr]bool)
	for _, addr := range publicationRecords(s) {
		targets[addr] = true
	}
	for _, entry := range s.Status.LoadBalancer.Ingress {
		if addr := ingressAddr(entry); c.allowedAddress(addr) {
			targets[addr] = true
		}
	}
	_, marked := s.Annotations[bindingKey]
	if err != nil || len(targets) > 0 || marked || slices.Contains(s.Finalizers, Finalizer) {
		c.addRequestHints(s, targets)
	}
	for _, res := range reservations {
		if res.Owner == owner {
			targets[res.VIP] = true
			if leaving && c.allowedAddress(res.VIP) {
				c.metrics.setCleanup(res, orphanCleanup, true)
			}
		}
	}
	for addr := range targets {
		if !c.allowedAddress(addr) {
			result = errors.Join(result, fmt.Errorf("VIP %s outside allowedVIPCIDRs", addr))
			continue
		}
		res := incus.Reservation{Owner: owner, VIP: addr}
		// The guarded disable verifies the full identity even for status hints.
		err := c.Store.DisableReservation(ctx, res)
		if errors.Is(err, incus.ErrConflict) || errors.Is(err, incus.ErrNotFound) {
			c.metrics.released(res)
			continue
		}
		if err != nil {
			result = errors.Join(result, fmt.Errorf("disable reservation %s: %w", addr, err))
		} else {
			found = true
			c.metrics.setCleanup(res, orphanCleanup, leaving)
		}
	}
	return found, result
}

func (c *Reconciler) collectReservations(ctx context.Context) error {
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
	for res, claims := range remaining {
		res.AllowUnmarked = claims.allowUnmarked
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
func (c *Reconciler) recoverReservation(ctx context.Context, res incus.Reservation) (bool, error) {
	var s corev1.Service
	key := client.ObjectKey{Namespace: res.Owner.Namespace, Name: res.Owner.Name}
	// A finalizer defers the cleanup decision to the Service pass. Only its
	// binding classification can supersede a previously confirmed exit claim.
	var cached corev1.Service
	if err := c.Client.Get(ctx, key, &cached); err == nil && string(cached.UID) == res.Owner.UID && slices.Contains(cached.Finalizers, Finalizer) {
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
		_, marked := s.Annotations[bindingKey]
		if marked || slices.Contains(s.Finalizers, Finalizer) {
			return true, nil
		}
		if s.DeletionTimestamp.IsZero() && Managed(&s, c.WatchNamespaces) {
			requested, _ := RequestedVIPs(&s, c.Allowed)
			removed := removedFromSpec(&s, addressFamily(res.VIP))
			if removed && requested == nil || !removed && (sourceRestriction(&s) != "" || ValidatePorts(&s) != nil) {
				c.metrics.setCleanup(res, slotCleanup, false)
				return true, c.Store.DisableReservation(ctx, res)
			}
			if !removed && (confirmedPublication(&s, res.VIP) || requested[addressFamily(res.VIP)] == res.VIP) {
				// The Service pass can reconstruct this lost metadata checkpoint.
				c.metrics.setCleanup(res, slotCleanup, false)
				return true, nil
			}
		}
	}
	// The Service has no checkpoint for this reservation. Recover only the
	// listed Incus object, without changing Service metadata or shared status.
	c.metrics.setCleanup(res, orphanCleanup, true)
	if err := c.Store.DeleteReservation(ctx, res); err != nil {
		// A denied or ambiguous DELETE can leave an active listener. The
		// disable operation performs its own identity check before the PUT.
		disableErr := c.Store.DisableReservation(ctx, res)
		if errors.Is(disableErr, incus.ErrNotFound) || errors.Is(disableErr, incus.ErrConflict) {
			c.metrics.released(res)
			disableErr = nil
		}
		return true, errors.Join(err, disableErr)
	}
	c.metrics.released(res)
	if c.vipReleased != nil {
		// A new Service with the previous owner's name can also be waiting.
		c.vipReleased(ctx, client.ObjectKey{Namespace: key.Namespace}, res.VIP)
	}
	return true, nil
}
