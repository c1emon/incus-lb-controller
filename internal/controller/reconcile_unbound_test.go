package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
)

type unboundReservationStore struct {
	*testLBStore
	listed []incus.Reservation
}

func (m *unboundReservationStore) Reservations(context.Context, string) ([]incus.Reservation, error) {
	return m.listed, nil
}

func (m *unboundReservationStore) ObservedReservations(_ context.Context, owner incus.ServiceOwner) ([]netip.Addr, error) {
	var addresses []netip.Addr
	for _, res := range m.listed {
		if res.Owner == owner {
			addresses = append(addresses, res.VIP)
		}
	}
	return addresses, nil
}

func (m *unboundReservationStore) DisableReservation(ctx context.Context, res incus.Reservation) error {
	if !slices.Contains(m.listed, res) {
		return incus.ErrConflict
	}
	return m.Disable(ctx, res.Owner.UID, res.VIP)
}

func (m *unboundReservationStore) EnsureReservation(ctx context.Context, res incus.Reservation, rules incus.Rules) error {
	if _, exists := m.lbs[res.VIP]; exists && !slices.Contains(m.listed, res) {
		return incus.ErrConflict
	}
	if err := m.Ensure(ctx, res.Owner, res.VIP, rules); err != nil {
		return err
	}
	if !slices.Contains(m.listed, res) {
		m.listed = append(m.listed, res)
	}
	return nil
}

func (m *unboundReservationStore) UpdateReservation(ctx context.Context, res incus.Reservation, rules incus.Rules) error {
	if !slices.Contains(m.listed, res) {
		return incus.ErrConflict
	}
	return m.UpdateOwned(ctx, res.Owner.UID, res.VIP, rules)
}

func (m *unboundReservationStore) DeleteReservation(ctx context.Context, res incus.Reservation) error {
	if !slices.Contains(m.listed, res) {
		return nil
	}
	if err := m.Delete(ctx, res.Owner.UID, res.VIP); err != nil {
		return err
	}
	m.listed = slices.DeleteFunc(m.listed, func(r incus.Reservation) bool { return r == res })
	return nil
}

func TestUnsafeServiceWithoutBinding(t *testing.T) {
	for _, damage := range []string{"missing annotation", "missing finalizer", "malformed", "old target", "both absent"} {
		t.Run(damage, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.steps(3)
			s := f.get()
			owner := incus.ServiceOwner{DeploymentUID: f.r.DeploymentUID, Namespace: s.Namespace, Name: s.Name, UID: string(s.UID)}
			foreign := owner
			foreign.DeploymentUID = "other-deployment"
			outside := netip.MustParseAddr("198.51.100.1")
			store := &unboundReservationStore{f.store, []incus.Reservation{
				{Owner: foreign, VIP: vipB}, {Owner: owner, VIP: vipA}, {Owner: owner, VIP: vipC}, {Owner: owner, VIP: outside},
			}}
			for _, res := range store.listed {
				store.lbs[res.VIP] = store.lbs[vipA]
			}
			f.r.Store = store
			f.edit(func(s *corev1.Service) {
				if damage == "missing finalizer" {
					s.Spec.Ports[0].NodePort = 0
				} else {
					s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"}
				}
				switch damage {
				case "both absent", "missing annotation":
					delete(s.Annotations, bindingKey)
				case "malformed":
					s.Annotations[bindingKey] = "{"
				case "old target":
					f.r.Endpoint = "https://new-incus.example"
				}
				if damage == "both absent" || damage == "missing finalizer" {
					s.Finalizers = nil
				}
			})
			before := f.get()
			if err := f.step(); !errors.Is(err, errOwnership) {
				t.Fatalf("expected unresolved ownership: %v", err)
			}
			for _, addr := range []netip.Addr{vipA, vipC} {
				if obj, ok := store.lbs[addr]; !ok || len(obj.rules.Ports)+len(obj.rules.Backends) != 0 {
					t.Fatalf("reservation %s was not preserved and closed", addr)
				}
			}
			if len(store.lbs[vipB].rules.Ports) == 0 || len(store.lbs[outside].rules.Ports) == 0 {
				t.Fatal("changed foreign or out-of-scope listener")
			}
			if damage == "missing finalizer" {
				f.assertEvent("InvalidPorts")
			} else {
				f.assertEvent("UnsupportedLoadBalancerSourceRanges")
			}
			after := f.get()
			condition := meta.FindStatusCondition(after.Status.Conditions, syncCondition)
			if condition == nil || condition.Reason != "OwnershipUnknown" || !slices.Equal(before.Finalizers, after.Finalizers) ||
				before.Annotations[bindingKey] != after.Annotations[bindingKey] || !hasIngress(after, vipA) {
				t.Fatal("lost ownership diagnosis or modified checkpoint or ingress")
			}
			if damage == "both absent" {
				store.lbs[vipA] = store.lbs[vipB]
				if err := f.view().collectReservations(f.ctx); err != nil {
					t.Fatal(err)
				}
				if obj, ok := store.lbs[vipA]; !ok || len(obj.rules.Ports)+len(obj.rules.Backends) != 0 {
					t.Fatal("collector failed to preserve and close active Service reservation")
				}
			}
		})
	}
}

func (m *unboundReservationStore) OwnsReservation(_ context.Context, res incus.Reservation) (bool, error) {
	return slices.Contains(m.listed, res), nil
}

func TestRecoverConfirmedPublicationWithoutMetadata(t *testing.T) {
	for _, scenario := range []string{"invalid request", "replacement", "lost ownership", "uncertain ownership", "type exit", "outside scope"} {
		t.Run(scenario, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.steps(3)
			s := f.get()
			s.Status.LoadBalancer.Ingress = append(s.Status.LoadBalancer.Ingress, corev1.LoadBalancerIngress{Hostname: "external.example"})
			if err := f.k.Status().Update(f.ctx, s); err != nil {
				t.Fatal(err)
			}
			f.edit(func(s *corev1.Service) {
				s.Finalizers = nil
				delete(s.Annotations, bindingKey)
				delete(s.Annotations, VIP4Annotation)
				if scenario == "replacement" {
					s.Annotations[VIP4Annotation] = vipB.String()
				}
				if scenario == "type exit" {
					s.Spec.Type = corev1.ServiceTypeClusterIP
					s.Spec.LoadBalancerClass = nil
				}
			})
			owner := incus.ServiceOwner{DeploymentUID: f.r.DeploymentUID, Namespace: s.Namespace, Name: s.Name, UID: string(s.UID)}
			scoped := &unboundReservationStore{f.store, []incus.Reservation{{Owner: owner, VIP: vipA}}}
			f.r.Store = scoped
			switch scenario {
			case "uncertain ownership", "outside scope":
				if scenario == "outside scope" {
					f.r.Allowed = nil
				} else {
					f.r.Store = ownershipReadFailure{f.store, vipA}
				}
				if err := f.step(); !errors.Is(err, errOwnership) {
					t.Fatalf("expected ownership uncertainty, got %v", err)
				}
				s := f.get()
				if !confirmedPublication(s, vipA) || !hasIngress(s, vipA) || len(s.Finalizers) != 0 {
					t.Fatal("uncertain recovery lost evidence or manufactured a checkpoint")
				}
				return
			case "lost ownership":
				scoped.listed[0].Owner.Name = "other-service"
				f.steps(2)
			case "type exit":
				f.steps(1)
			default:
				if err := f.view().collectReservations(f.ctx); err != nil {
					t.Fatal(err)
				}
				f.steps(1)
				b, err := f.r.loadBinding(f.get())
				if err != nil || b == nil || b.Families[corev1.IPv4Protocol].Current != vipA || len(f.store.lbs) != 1 {
					t.Fatalf("failed to checkpoint old publication before external work: %+v, %v", b, err)
				}
				f.steps(5)
			}
			after := f.get()
			if !slices.ContainsFunc(after.Status.LoadBalancer.Ingress, func(e corev1.LoadBalancerIngress) bool { return e.Hostname == "external.example" }) {
				t.Fatal("removed another writer's ingress")
			}
			switch scenario {
			case "type exit":
				if hasIngress(after, vipA) || confirmedPublication(after, vipA) || len(f.store.lbs[vipA].rules.Ports) != 0 {
					t.Fatal("exited Service kept a publication or live listener")
				}
			case "lost ownership":
				if hasIngress(after, vipA) || confirmedPublication(after, vipA) || f.store.created[vipA] != 1 || len(f.store.lbs[vipA].rules.Ports) == 0 {
					t.Fatal("stale publication survived or a load balancer was modified")
				}
			case "replacement":
				if _, old := f.store.lbs[vipA]; old || hasIngress(after, vipA) || !confirmedPublication(after, vipB) || !hasIngress(after, vipB) {
					t.Fatal("replacement failed to retire old address or publish new one")
				}
			case "invalid request":
				if !confirmedPublication(after, vipA) || !hasIngress(after, vipA) || len(f.store.lbs[vipA].rules.Ports) == 0 || f.store.created[vipA] != 1 {
					t.Fatal("invalid declaration lost the working publication")
				}
			}
		})
	}
}

func TestRebindAfterLastPublicationLosesDeploymentOwnership(t *testing.T) {
	for _, requested := range []netip.Addr{vipA, vipB} {
		t.Run(requested.String(), func(t *testing.T) {
			f := newReconcileFixture(t)
			f.steps(4)
			foreign := f.store.lbs[vipA]
			foreign.deploymentUID = "another-deployment"
			f.store.lbs[vipA] = foreign
			f.edit(func(s *corev1.Service) {
				s.Finalizers = nil
				delete(s.Annotations, bindingKey)
				s.Annotations[VIP4Annotation] = requested.String()
				s.Spec.Ports[0].NodePort = 31222
			})
			f.steps(1)
			f.status(false)
			f.restart()
			for range 5 {
				if err := f.step(); err != nil && !(requested == vipA && errors.Is(err, incus.ErrConflict)) {
					t.Fatal(err)
				}
			}
			b, err := f.r.loadBinding(f.get())
			if err != nil || b == nil || !b.RequireReservationIdentity {
				t.Fatal("missing strict reservation identity", err)
			}
			if requested == vipA {
				f.status(false)
				f.assertEvent("VIPConflict")
			} else {
				f.status(true, vipB)
			}
			if got := f.store.lbs[vipA]; got.owner() != foreign.owner() || len(got.rules.Backends) != 1 || got.rules.Backends[0].TargetPort != "31080" {
				t.Fatal("changed the other deployment's listener")
			}
		})
	}
}

func TestLegacyBindingCannotAuthorizeUnmarkedListener(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(4)
	s := f.get()
	b, err := f.r.loadBinding(s)
	if err != nil || b == nil || !b.RequireReservationIdentity {
		t.Fatal("new binding missing strict identity", err)
	}
	b.RequireReservationIdentity = false
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "requireReservationIdentity") {
		t.Fatal("expected the legacy binding format")
	}
	f.edit(func(s *corev1.Service) {
		s.Annotations[bindingKey] = string(raw)
		s.Spec.Ports[0].NodePort = 31222
	})
	old := f.store.lbs[vipA]
	old.deploymentUID, old.namespace, old.name = "", "", ""
	f.store.lbs[vipA] = old
	f.restart()
	if first, second := f.step(), f.step(); first == nil && second == nil {
		t.Fatal("unmarked listener accepted")
	}
	if got := f.store.lbs[vipA]; len(got.rules.Backends) != 1 || got.rules.Backends[0].TargetPort != "31080" || got.owner() != old.owner() {
		t.Fatal("binding alone authorized a write to an unmarked listener")
	}
}

func TestLegacyBindingScopeAcrossRotationAndExit(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(4)
	b, err := f.r.loadBinding(f.get())
	if err != nil {
		t.Fatal(err)
	}
	b.RequireReservationIdentity = false
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	original := f.store.lbs[vipA]
	markerless := original
	markerless.deploymentUID, markerless.namespace, markerless.name = "", "", ""
	foreign := original
	foreign.deploymentUID = "another-deployment"
	f.store.lbs[vipA], f.store.lbs[vipB], f.store.lbs[vipC] = markerless, markerless, foreign
	f.edit(func(s *corev1.Service) {
		s.Annotations[bindingKey] = string(raw)
		s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"}
	})
	if err := f.step(); err == nil {
		t.Fatal("expected unverified listener")
	}
	for _, vip := range []netip.Addr{vipA, vipB, vipC} {
		if len(f.store.lbs[vip].rules.Ports) == 0 {
			t.Fatalf("unverified VIP %s modified", vip)
		}
	}
	// Restore the verified current owner before testing the candidate.
	f.store.lbs[vipA] = original
	b.RequireReservationIdentity = true
	raw, err = json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	f.edit(func(s *corev1.Service) { s.Annotations[bindingKey] = string(raw) })
	f.steps(2)
	f.edit(func(s *corev1.Service) {
		s.Spec.LoadBalancerSourceRanges = nil
		s.Annotations[VIP4Annotation] = vipB.String()
		s.Spec.Ports[0].NodePort = 31234
	})
	f.steps(1)
	f.restart()
	if err := f.step(); err == nil || f.store.lbs[vipB].rules.Backends[0].TargetPort != "31080" {
		t.Fatal("new candidate accepted an unmarked object")
	}
	f.status(false, vipA)
	delete(f.store.lbs, vipB)
	f.steps(5)
	f.status(true, vipB)
	if _, ok := f.store.lbs[vipA]; ok || f.store.lbs[vipB].owner() != original.owner() {
		t.Fatal("failed to retire old listener or create fully marked replacement")
	}
	f.store.lbs[vipA] = markerless
	f.request(vipA)
	f.steps(1)
	if err := f.step(); err == nil || f.store.lbs[vipA].rules.Backends[0].TargetPort != "31080" {
		t.Fatal("retired VIP retained markerless compatibility")
	}
	delete(f.store.lbs, vipA)
	f.edit(func(s *corev1.Service) { s.Spec.Type = corev1.ServiceTypeClusterIP })
	f.steps(2)
	if got := f.store.lbs[vipC]; got.owner() != foreign.owner() || len(got.rules.Ports) != 1 || got.rules.Backends[0].TargetPort != "31080" {
		t.Fatal("changed the other deployment's unrecorded listener")
	}
	if slices.Contains(f.get().Finalizers, Finalizer) {
		t.Fatal("foreign reservation kept legacy binding from releasing its finalizer")
	}
}
