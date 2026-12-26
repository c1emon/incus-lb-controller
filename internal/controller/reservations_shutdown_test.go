package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/lxc/incus/v7/shared/api"
	corev1 "k8s.io/api/core/v1"
)

type partialReservationList struct {
	*unboundReservationStore
	listErr error
}

type shutdownProbe struct {
	*testLBStore
	ownsCalls  int
	attempts   []incus.Reservation
	disableErr error
}

func (p *shutdownProbe) OwnsReservation(ctx context.Context, res incus.Reservation) (bool, error) {
	p.ownsCalls++
	return p.testLBStore.OwnsReservation(ctx, res)
}

func (p *shutdownProbe) ReadVIP(ctx context.Context, dep string, ip netip.Addr) (incus.Snapshot, error) {
	s, e := p.testLBStore.ReadVIP(ctx, dep, ip)
	p.attempts = append(p.attempts, s.Reservation)
	if p.disableErr != nil {
		return incus.Snapshot{}, p.disableErr
	}
	return s, e
}

func TestUnboundShutdownGuardedDisable(t *testing.T) {
	for _, tc := range []struct {
		name       string
		hint       bool
		disableErr error
		wantFound  bool
		wantErr    error
	}{
		{name: "request alone"},
		{name: "owned", hint: true, wantFound: true},
		{name: "missing", hint: true, disableErr: incus.ErrNotFound},
		{name: "foreign", hint: true, disableErr: incus.ErrConflict},
		{name: "unknown", hint: true, disableErr: context.DeadlineExceeded, wantErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReconcileFixture(t)
			s := f.get()
			if tc.hint {
				s.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: vipA.String()}}
				owner := f.r.serviceOwner(s)
				f.store.lbs[vipA] = storedLB{uid: owner.UID, namespace: owner.Namespace, name: owner.Name, deploymentUID: owner.DeploymentUID, rules: incus.Rules{Ports: []api.NetworkLoadBalancerPort{{}}}}
			}
			store := &shutdownProbe{testLBStore: f.store, disableErr: tc.disableErr}
			f.r.Store = store
			found, err := f.view().disableUnboundReservations(f.ctx, s)
			if found != tc.wantFound || !errors.Is(err, tc.wantErr) {
				t.Fatalf("got found=%v err=%v", found, err)
			}
			if tc.hint && (len(f.store.lbs[vipA].rules.Ports) == 0) != tc.wantFound {
				t.Fatal("unexpected listener change")
			}
			if store.ownsCalls != 0 {
				t.Fatalf("performed %d redundant ownership checks", store.ownsCalls)
			}
			var want []incus.Reservation
			if tc.hint {
				want = []incus.Reservation{{Owner: f.r.serviceOwner(s), VIP: vipA}}
			}
			if !slices.Equal(store.attempts, want) {
				t.Fatalf("disable attempts %v, want %v", store.attempts, want)
			}
		})
	}
}

func (m partialReservationList) Reservations(context.Context, string) ([]incus.Reservation, error) {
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
				delete(s.Annotations, lbapi.BindingAnnotation)
				s.Finalizers = nil
				s.Annotations[lbapi.VIP4Annotation] = vipB.String()
				s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"}
			})
			err := f.step()
			if listErr == nil && !errors.Is(err, errOwnership) || listErr != nil && !errors.Is(err, listErr) {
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
