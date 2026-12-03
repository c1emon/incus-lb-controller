package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type reservationStore interface {
	Reservations(context.Context, string, string) ([]incus.Reservation, error)
	DeleteReservation(context.Context, incus.Reservation) error
}

type reservationCollector struct{ *Reconciler }

func (*reservationCollector) NeedLeaderElection() bool { return true }

func (c *reservationCollector) Start(ctx context.Context) error {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := c.collect(ctx); err != nil && ctx.Err() == nil {
			ctrl.LoggerFrom(ctx).Error(err, "recover Service reservations")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	return nil
}

func (c *reservationCollector) collect(ctx context.Context) error {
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

func (c *reservationCollector) recoverReservation(ctx context.Context, res incus.Reservation) error {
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
	if apierrors.IsNotFound(err) || string(s.UID) != res.Owner.UID {
		return c.Store.DeleteReservation(ctx, res)
	}
	// For a surviving Service the normal controller serializes external writes.
	// Reattach an orphaned reservation with a resourceVersion-guarded update.
	// A stale list can only trigger another ownership check in reconciliation.
	if slices.Contains(s.Finalizers, Finalizer) {
		return nil
	}
	// Deletion is irreversible. Another controller may hold its own finalizer indefinitely.
	if !s.DeletionTimestamp.IsZero() {
		return c.Store.DeleteReservation(ctx, res)
	}
	if _, exists := s.Annotations[bindingKey]; exists {
		return nil
	}
	owned, err := c.Store.Owns(ctx, res.Owner.UID, res.VIP)
	if err != nil || !owned {
		return err
	}
	fb := &familyBinding{}
	fb.reserve(&s, res.VIP)
	b := &binding{
		UID: res.Owner.UID, Endpoint: c.Endpoint, Project: c.Project, Network: c.Network,
		Families: map[corev1.IPFamily]*familyBinding{addressFamily(res.VIP): fb}, InventoryPending: true,
	}
	_, err = newReconcilePass(c.Reconciler, &s, b).saveBinding(ctx)
	return err
}
