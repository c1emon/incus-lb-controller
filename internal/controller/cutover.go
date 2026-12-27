package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
)

// CheckCutover is a one-shot read-only gate for coordinated upgrade and
// downgrade. Never run the empty-inventory requirement on ordinary restarts.
func (r *Reconciler) CheckCutover(ctx context.Context, writersSettled bool, networkCheck func(context.Context) error) error {
	if !writersSettled || len(r.pendingBindings)+len(r.pendingClaims) > 0 {
		return errors.New("previous writers, late operations or rollback remain unverified")
	}
	cs, err := r.listClaims(ctx)
	if err != nil {
		return fmt.Errorf("incomplete Claim inventory: %w", err)
	}
	if len(cs) > 0 {
		return fmt.Errorf("shared protocol still has %d Claims", len(cs))
	}
	v := reconcileView{Reconciler: r}
	services, err := v.services(ctx)
	if err != nil {
		return fmt.Errorf("incomplete Service inventory: %w", err)
	}
	for i := range services {
		s := &services[i]
		if _, ok := s.Annotations[lbapi.BindingAnnotation]; ok || slices.Contains(s.Finalizers, lbapi.ServiceFinalizer) {
			return fmt.Errorf("Service %s/%s still has controller responsibilities", s.Namespace, s.Name)
		}
	}
	if networkCheck == nil {
		return errors.New("missing network inventory")
	}
	return networkCheck(ctx)
}
