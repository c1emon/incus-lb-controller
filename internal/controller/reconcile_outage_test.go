package controller

import (
	"context"
	"testing"
	"time"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type failedAPIList struct {
	client.Reader
	services bool
}

func (r failedAPIList) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	_, service := list.(*corev1.ServiceList)
	_, claims := list.(*lbapi.VIPReservationClaimList)
	if service && r.services || claims && !r.services {
		return context.DeadlineExceeded
	}
	return r.Reader.List(ctx, list, opts...)
}

func TestOwnerlessStopDuringClaimOutage(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("missing", f.get()))
	rules := m.lbs[vipA].rules
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	f.steps(2)
	empty := m.lbs[vipA]
	if empty.uid != "" || len(empty.rules.Ports) != 0 || len(m.marks[vipA]) != 1 {
		t.Fatal("expected empty protected LB")
	}
	delete(m.marks, vipA)
	empty.rules = rules
	m.lbs[vipA] = empty
	misroute(t, f, m)
	f.restart()
	f.r.Reader = failedAPIList{f.k, false}
	if _, err := f.r.Reconcile(f.ctx, ctrl.Request{}); err == nil || len(m.lbs[vipA].rules.Ports) > 0 {
		t.Fatal("missed ownerless stop", err)
	}
	f.restart()
	for range 3 {
		c = attemptClaim(t, f, c)
	}
	if c.Status.Result != "Unknown" || len(m.marks[vipA]) != 1 || m.marks[vipA][0].InvalidationPending != "Unverified" {
		t.Fatal("unverified hold reported continuous", c.Status)
	}
}

func TestServiceFirstWithClaimListUnavailable(t *testing.T) {
	for _, indexed := range []bool{true, false} {
		f, m := claimFixture(t)
		f.steps(5)
		c := makeClaim(t, f, explicit("missing", f.get()))
		delete(m.marks, vipA)
		misroute(t, f, m)
		f.r.Reader = failedAPIList{f.k, false}
		if indexed {
			f.r.watch = cache.NewSharedIndexInformer(nil, &unstructured.Unstructured{}, 0, cache.Indexers{interestIndex: claimKeys})
			u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"vip": vipA.String()}}}
			u.SetName(c.Name)
			u.SetUID(c.UID)
			if err := f.r.watch.GetIndexer().Add(u); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.step(); err == nil || len(m.lbs[vipA].rules.Ports) != 0 {
			t.Fatal("missed stop", err)
		}
		f.restart()
		for range 3 {
			c = attemptClaim(t, f, c)
		}
		if indexed && c.Status.Result != "Invalidated" || !indexed && (c.Status.Result != "Unknown" || len(m.marks[vipA]) != 1 || m.marks[vipA][0].InvalidationPending != "Unverified") {
			t.Fatal("lost stop during outage", indexed, c.Status, m.marks)
		}
	}
}

func TestStopWithoutMarkerAndClaimList(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("missing", f.get()))
	delete(m.marks, vipA)
	misroute(t, f, m)
	f.r.Reader = failedAPIList{f.k, false}
	c = attemptClaim(t, f, c)
	if len(m.lbs[vipA].rules.Ports) != 0 || len(m.marks[vipA]) != 0 || c.Status.Result != lbapi.ResultInvalidated {
		t.Fatal("emergency stop must report directly without changing membership", c.Status)
	}
	f.restart()
	c = attemptClaim(t, f, c)
	if c.Status.Result != "Invalidated" {
		t.Fatal(c.Status)
	}
}

func TestStopWithoutMarkerAndServiceList(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("missing", f.get()))
	delete(m.marks, vipA)
	misroute(t, f, m)
	f.r.Reader = failedAPIList{f.k, true}
	if f.step() == nil || len(m.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("failed to stop stale listener during outage")
	}
	if marks := m.marks[vipA]; len(marks) != 0 {
		t.Fatal("emergency stop changed membership", marks)
	}
	f.restart()
	c = attemptClaim(t, f, c)
	if c.Status.Result != "Unknown" || c.Status.Reason != lbapi.ReasonPreviouslyReserved {
		t.Fatal(c.Status)
	}
}

func TestCandidateDuringClaimOutage(t *testing.T) {
	testCandidateDuringOutage(t, false)
}

func TestCandidateDuringServiceOutage(t *testing.T) {
	testCandidateDuringOutage(t, true)
}

func testCandidateDuringOutage(t *testing.T, services bool) {
	t.Helper()
	for _, rollback := range []bool{false, true} {
		for _, global := range []bool{false, true} {
			for _, published := range []bool{false, true} {
				f, m := claimFixture(t)
				f.steps(5)
				checkpoint := f.get().Annotations[lbapi.BindingAnnotation]
				f.request(vipB)
				f.steps(1)
				if !published {
					f.r.Client = cleanupStatusConflict{f.k}
				}
				_ = f.step()
				if confirmedPublication(f.get(), vipB) != published || len(m.lbs[vipB].rules.Ports) == 0 {
					t.Fatal("candidate fixture")
				}
				if published {
					c := proposal("transfer", f.get())
					c.Spec.VIP = vipB.String()
					c.Spec.ServiceRef.UID = "another"
					c.Finalizers = []string{f.r.marker()}
					if err := f.k.Create(f.ctx, c); err != nil {
						t.Fatal(err)
					}
					m.marks[vipB] = []incus.Mark{{UID: string(c.UID), Generation: c.Generation}}
				} else {
					f.request(vipC)
				}
				if rollback {
					f.edit(func(s *corev1.Service) { s.Annotations[lbapi.BindingAnnotation] = checkpoint })
				}
				f.restart()
				f.r.Reader = failedAPIList{f.k, services}
				req := f.req
				if global {
					req = ctrl.Request{}
				}
				if _, err := f.r.Reconcile(f.ctx, req); err == nil {
					t.Fatal("missing outage error")
				}
				if len(m.lbs[vipA].rules.Ports) == 0 || len(m.lbs[vipB].rules.Ports) > 0 || m.lbs[vipB].uid == "" || m.lbs[vipC].uid != "" {
					t.Fatalf("unsafe candidate during outage global=%v published=%v", global, published)
				}
			}
		}
	}
}

type failedStop struct{ *testLBStore }

func (m failedStop) Commit(context.Context, incus.Snapshot, incus.Snapshot, string) error {
	return &incus.CommitError{Outcome: incus.Unsent, Err: context.DeadlineExceeded}
}

func TestExitCountDuringClaimOutage(t *testing.T) {
	f, m := claimFixture(t)
	f.r.metrics = new(controllerMetrics)
	f.steps(5)
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	f.r.Reader = failedAPIList{f.k, false}
	f.r.Store = failedStop{m}
	if f.step() == nil || f.r.metrics.count() != 1 || len(m.lbs[vipA].rules.Ports) == 0 {
		t.Fatal("failed stop not counted", f.r.metrics.count())
	}
	f.r.Store = m
	if f.step() == nil || f.r.metrics.count() != 1 || len(m.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("pending detach not counted")
	}
	f.r.Reader = f.k
	f.steps(1)
	if f.r.metrics.count() != 0 {
		t.Fatal("cleanup still pending")
	}
}

type offlineInventory struct{ failedVIPRead }

func (offlineInventory) Reservations(context.Context, string) ([]incus.Reservation, error) {
	return nil, context.DeadlineExceeded
}

func TestInventoryFailureWithdrawsSuccess(t *testing.T) {
	f, _ := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("endpoint", f.get()))
	if c.Status.Result != "Reserved" {
		t.Fatal(c.Status)
	}
	for range 2 {
		f.r.Store = offlineInventory{failedVIPRead{f.r.Store.(*testLBStore)}}
		c = attemptClaim(t, f, c)
		if c.Status.Result != "Unknown" || c.Status.Reason != lbapi.ReasonPreviouslyReserved {
			t.Fatal("stale receipt", c.Status)
		}
		f.restart()
	}
	c = runClaim(t, f, c, 1)
	if c.Status.Result != "Reserved" {
		t.Fatal(c.Status)
	}
}

func TestClaimListFailureWithdrawsReadableSuccess(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("protect", f.get()))
	delete(m.lbs, vipA)
	delete(m.marks, vipA)
	f.r.Reader = failedAPIList{f.k, false}
	c = attemptClaim(t, f, c)
	// The Claim list failed, but a direct read proved the reservation gone.
	if c.Status.Result != "Invalidated" || c.Status.Protection.History != "Invalidated" {
		t.Fatal(c.Status)
	}
	f.restart()
	if c = attemptClaim(t, f, c); c.Status.Result != "Invalidated" {
		t.Fatal(c.Status)
	}
}

func TestOutagePrunesRemovedListenerMetrics(t *testing.T) {
	f, _ := claimFixture(t)
	f.r.metrics = new(controllerMetrics)
	f.r.Selector = map[string]string{"absent": "yes"}
	f.steps(5)
	if f.r.metrics.listeners.count(corev1.IPv4Protocol) != 1 {
		t.Fatal("missing initial metric")
	}
	f.r.Reader = failedAPIList{f.k, false}
	f.edit(func(s *corev1.Service) { s.Spec.Ports[0].Port++ })
	_ = f.step()
	if f.r.metrics.listeners.count(corev1.IPv4Protocol) != 0 {
		t.Fatal("still counted deleted port")
	}
}

type hangingClaimGet struct{ failedAPIList }

func (r hangingClaimGet) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*claim); ok {
		<-ctx.Done()
		return ctx.Err()
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func TestClaimTimeoutDoesNotCancelShutdown(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("hold", f.get()))
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	f.r.Reader = hangingClaimGet{failedAPIList{f.k, false}}
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	_, err := f.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(c)})
	if err == nil || ctx.Err() != nil || len(m.lbs[vipA].rules.Ports) != 0 || m.lbs[vipA].uid == "" {
		t.Fatal("cleanup blocked by Claim API", err)
	}
}

type slowScan struct{ *testLBStore }

func (m slowScan) Reservations(ctx context.Context, dep string) ([]incus.Reservation, error) {
	time.Sleep(1100 * time.Millisecond)
	return m.testLBStore.Reservations(ctx, dep)
}

type respectDeadline struct{ failedAPIList }

func (r respectDeadline) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func TestWithdrawSuccessAfterSlowScan(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("slow", f.get()))
	f.r.Reader = respectDeadline{failedAPIList{f.k, false}}
	f.r.Store = slowScan{m}
	c = attemptClaim(t, f, c)
	if c.Status.Result != "Unknown" || c.Status.Reason != lbapi.ReasonPreviouslyReserved {
		t.Fatal("expired fallback write deadline", c.Status)
	}
}
