package controller

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
)

type partialReservationList struct {
	*unboundReservationStore
	listErr error
}

func (m partialReservationList) Reservations(context.Context, string, string) ([]incus.Reservation, error) {
	return nil, m.listErr
}

func TestShutdownKnownVIPsIndependentOfInventory(t *testing.T) {
	for _, listErr := range []error{nil, errors.New("inventory unavailable")} {
		name := "empty list"
		if listErr != nil {
			name = "failed list"
		}
		t.Run(name, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.steps(3)
			s := f.get()
			owner := incus.ServiceOwner{DeploymentUID: f.r.DeploymentUID, Namespace: s.Namespace, Name: s.Name, UID: string(s.UID)}
			foreign := owner
			foreign.DeploymentUID = "another deployment"
			f.r.Store = partialReservationList{&unboundReservationStore{f.store, []incus.Reservation{
				{Owner: owner, VIP: vipA}, {Owner: owner, VIP: vipB}, {Owner: foreign, VIP: vipC},
			}}, listErr}
			f.store.lbs[vipB], f.store.lbs[vipC] = f.store.lbs[vipA], f.store.lbs[vipA]
			// A is only in the publication record, B is a requested candidate,
			// and C is visible in shared ingress but belongs to another deployment.
			s.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: vipC.String()}}
			if err := f.k.Status().Update(f.ctx, s); err != nil {
				t.Fatal(err)
			}
			f.edit(func(s *corev1.Service) {
				delete(s.Annotations, bindingKey)
				s.Finalizers = nil
				s.Annotations[VIPsAnnotation] = vipB.String()
				s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"}
			})
			err := f.step()
			if !errors.Is(err, errOwnership) || listErr != nil && !errors.Is(err, listErr) {
				t.Fatalf("missing unresolved ownership or inventory error: %v", err)
			}
			for _, addr := range []netip.Addr{vipA, vipB} {
				lb, exists := f.store.lbs[addr]
				if !exists || len(lb.rules.Ports)+len(lb.rules.Backends) != 0 {
					t.Fatalf("owned VIP %s was not preserved and closed", addr)
				}
			}
			if len(f.store.lbs[vipC].rules.Ports) == 0 {
				t.Fatal("closed another deployment's listener")
			}
		})
	}
}
