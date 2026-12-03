package controller

import (
	"context"
	"errors"
	"fmt"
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

func (c *Reconciler) disableUnboundReservations(ctx context.Context, s *corev1.Service) error {
	owner := incus.ServiceOwner{DeploymentUID: c.DeploymentUID, Namespace: s.Namespace, Name: s.Name, UID: string(s.UID)}
	if owner.DeploymentUID == "" || owner.Namespace == "" || owner.Name == "" || owner.UID == "" {
		return errors.New("missing reservation scope")
	}
	reservations, err := c.Store.Reservations(ctx, owner.DeploymentUID, owner.Namespace)
	if err != nil {
		return fmt.Errorf("list Service reservations: %w", err)
	}
	var result error
	for _, res := range reservations {
		if res.Owner != owner {
			continue
		}
		// Even a successfully closed listener still lacks a valid checkpoint.
		if result == nil {
			result = errors.New("Service reservation without a valid binding")
		}
		if !c.allowedAddress(res.VIP) {
			result = errors.Join(result, fmt.Errorf("owned VIP %s outside allowedVIPCIDRs", res.VIP))
			continue
		}
		if err := c.Store.DisableReservation(ctx, res); err != nil {
			result = errors.Join(result, fmt.Errorf("disable reservation %s: %w", res.VIP, err))
		}
	}
	return result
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
		return err
	}
	if c.vipReleased != nil {
		// A new Service with the previous owner's name can also be waiting.
		c.vipReleased(ctx, client.ObjectKey{Namespace: key.Namespace}, res.VIP)
	}
	return nil
}
