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

type reservationStore interface {
	Reservations(context.Context, string, string) ([]incus.Reservation, error)
	DeleteReservation(context.Context, incus.Reservation) error
}

func (c *Reconciler) disableUnboundReservations(ctx context.Context, s *corev1.Service) (bool, error) {
	owner := incus.ServiceOwner{DeploymentUID: c.DeploymentUID, Namespace: s.Namespace, Name: s.Name, UID: string(s.UID)}
	if owner.DeploymentUID == "" || owner.Namespace == "" || owner.Name == "" || owner.UID == "" {
		return false, errors.New("missing reservation scope")
	}
	reservations, err := c.Store.Reservations(ctx, owner.DeploymentUID, owner.Namespace)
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
		requested, _ := RequestedVIPs(s, c.Allowed)
		for _, addr := range requested {
			targets[addr] = true
		}
	}
	for _, res := range reservations {
		if res.Owner == owner {
			targets[res.VIP] = true
		}
	}
	for addr := range targets {
		if !c.allowedAddress(addr) {
			result = errors.Join(result, fmt.Errorf("VIP %s outside allowedVIPCIDRs", addr))
			continue
		}
		res := incus.Reservation{Owner: owner, VIP: addr}
		owned, err := c.Store.OwnsReservation(ctx, res)
		if err != nil {
			result = errors.Join(result, fmt.Errorf("check reservation %s: %w", addr, err))
			continue
		}
		if !owned {
			continue
		}
		// DisableReservation rechecks the full identity before its guarded update.
		err = c.Store.DisableReservation(ctx, res)
		if errors.Is(err, incus.ErrConflict) || errors.Is(err, incus.ErrNotFound) {
			continue
		}
		if err != nil {
			result = errors.Join(result, fmt.Errorf("disable reservation %s: %w", addr, err))
		} else {
			found = true
		}
	}
	return found, result
}

func (c *Reconciler) collectReservations(ctx context.Context) error {
	if c.DeploymentUID == "" || c.Namespace == "" {
		return errors.New("missing deployment scope")
	}
	reservations, err := c.Store.Reservations(ctx, c.DeploymentUID, c.Namespace)
	if err != nil {
		return err
	}
	var result error
	for _, res := range reservations {
		o := res.Owner
		if o.DeploymentUID != c.DeploymentUID || o.Namespace != c.Namespace || o.UID == "" || len(validation.IsDNS1123Label(o.Name)) != 0 || !c.allowedAddress(res.VIP) {
			continue
		}
		if err := c.recoverReservation(ctx, res); err != nil {
			result = errors.Join(result, fmt.Errorf("recover reservation %s: %w", res.VIP, err))
		}
	}
	return result
}

func (c *Reconciler) recoverReservation(ctx context.Context, res incus.Reservation) error {
	var s corev1.Service
	key := client.ObjectKey{Namespace: res.Owner.Namespace, Name: res.Owner.Name}
	// The cache may postpone recovery. Only an authoritative read can authorize it.
	var cached corev1.Service
	if err := c.Client.Get(ctx, key, &cached); err == nil && string(cached.UID) == res.Owner.UID && slices.Contains(cached.Finalizers, Finalizer) {
		return nil
	}
	err := c.Reader.Get(ctx, key, &s)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err == nil && (s.UID == "" || client.ObjectKeyFromObject(&s) != key) {
		return errors.New("incomplete Service ownership response")
	}
	if err == nil && string(s.UID) == res.Owner.UID {
		_, marked := s.Annotations[bindingKey]
		if marked || slices.Contains(s.Finalizers, Finalizer) {
			return nil
		}
		if s.DeletionTimestamp.IsZero() && Managed(&s, c.Namespace) {
			if len(s.Spec.LoadBalancerSourceRanges) > 0 || ValidatePorts(&s) != nil {
				return c.Store.DisableReservation(ctx, res)
			}
			if confirmedPublication(&s, res.VIP) {
				// The Service pass can reconstruct this lost metadata checkpoint.
				return nil
			}
		}
	}
	// The Service has no checkpoint for this reservation. Recover only the
	// listed Incus object, without changing Service metadata or shared status.
	if err := c.Store.DeleteReservation(ctx, res); err != nil {
		// A denied or ambiguous DELETE can leave an active listener. The
		// disable operation performs its own identity check before the PUT.
		disableErr := c.Store.DisableReservation(ctx, res)
		if errors.Is(disableErr, incus.ErrNotFound) || errors.Is(disableErr, incus.ErrConflict) {
			disableErr = nil
		}
		return errors.Join(err, disableErr)
	}
	if c.vipReleased != nil {
		// A new Service with the previous owner's name can also be waiting.
		c.vipReleased(ctx, client.ObjectKey{Namespace: key.Namespace}, res.VIP)
	}
	return nil
}
