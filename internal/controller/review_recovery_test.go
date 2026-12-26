package controller

import (
	"context"
	"encoding/json"
	"net/netip"
	"testing"
	"time"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestIncompleteBindingStillBlocksLateDelete(t *testing.T) {
	f, m := claimFixture(t)
	next := f.get()
	f.steps(5)
	f.edit(func(s *core.Service) {
		b, e := f.r.loadBinding(s)
		if e != nil {
			t.Fatal(e)
		}
		b.UnresolvedWrites = map[netip.Addr]string{vipB: "DELETE"}
		raw, e := json.Marshal(b)
		if e != nil {
			t.Fatal(e)
		}
		s.Annotations[bindingKey] = string(raw)
		s.Finalizers = nil
	})
	next.Name = "next"
	next.UID = "next"
	next.ResourceVersion = ""
	next.Annotations[VIP4Annotation] = vipB.String()
	if e := f.k.Create(f.ctx, next); e != nil {
		t.Fatal(e)
	}
	f.restart()
	f.req.Name = next.Name
	for range 5 {
		_ = f.step()
	}
	if _, ok := m.lbs[vipB]; ok || hasIngress(f.get(), vipB) {
		t.Fatal("ignored unresolved DELETE")
	}
}

func TestReleaseCannotEraseUnreportedPost(t *testing.T) {
	f, m := claimFixture(t)
	c := explicit("hold", f.get())
	c.Spec.RequireAllocated = false
	c.Spec.ServiceRef = nil
	c.Spec.Protocol = ""
	c.Spec.ServicePort = 0
	c = makeClaim(t, f, c)
	if c.Status.Result != "Pending" {
		t.Fatal(c.Status)
	}
	f.request(vipC)
	store := &lostCreation{claimStore: m}
	f.r.Store = store
	f.r.Client = cleanupStatusConflict{f.k}
	c = attemptClaim(t, f, c)
	if !store.sent || c.Status.Result != "Pending" {
		t.Fatal("expected unrecorded POST", c.Status)
	}
	c.Generation++
	c.Spec.Intent = "Release"
	c.Spec.RequestID = "release"
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.r.Client = f.k
	c = attemptClaim(t, f, c)
	f.restart()
	for range 3 {
		c = attemptClaim(t, f, c)
	}
	if c.Status.Result != "Unknown" || c.Status.Reason != "ReleaseUnverified" || c.Status.Message != unresolvedPrefix+vipA.String()+" POST" {
		t.Fatal(c.Status)
	}
}

type disappearingLB struct {
	*claimStore
	seen bool
}

func (m *disappearingLB) ReadVIP(ctx context.Context, dep string, ip netip.Addr) (incus.Snapshot, error) {
	snap, e := m.claimStore.ReadVIP(ctx, dep, ip)
	if !m.seen && ip == vipA {
		m.seen = true
		delete(m.marks, ip)
		delete(m.lbs, ip)
	}
	return snap, e
}
func TestOrdinaryRepairChecksActualCreateSnapshot(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	o := makeClaim(t, f, proposal("admin", f.get()))
	ext := makeClaim(t, f, explicit("endpoint", f.get()))
	f.r.Store = &disappearingLB{claimStore: m}
	o = attemptClaim(t, f, o)
	if _, ok := m.lbs[vipA]; ok && runClaim(t, f, ext, 0).Status.Result != "Invalidated" {
		t.Fatal("recreated before invalidation")
	}
	f.r.Client = cleanupStatusConflict{f.k}
	_ = attemptClaim(t, f, o)
	if _, ok := m.lbs[vipA]; ok && runClaim(t, f, ext, 0).Status.Result != "Invalidated" {
		t.Fatal("status conflict masked interruption")
	}
	f.restart()
	for range 3 {
		o = attemptClaim(t, f, o)
		ext = attemptClaim(t, f, ext)
	}
	if ext.Status.Result != "Invalidated" || o.Status.Result != "Reserved" {
		t.Fatal(o.Status, ext.Status)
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
	if c.Status.Result != "Unknown" || c.Status.Reason != previous {
		t.Fatal(c.Status)
	}
	f.restart()
	if c = attemptClaim(t, f, c); c.Status.Result != "Invalidated" {
		t.Fatal(c.Status)
	}
}

func TestMisdeletedProtectionRebuildsOriginalHold(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("hold", f.get()))
	original := m.marks[vipA][0]
	if e := f.k.Delete(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 2)
	delete(m.lbs, vipA)
	delete(m.marks, vipA)
	c = attemptClaim(t, f, c)
	if c.Status.Result != "Invalidated" {
		t.Fatal(c.Status)
	}
	f.restart()
	for range 3 {
		c = attemptClaim(t, f, c)
	}
	if c.Status.Result != "Invalidated" || len(m.marks[vipA]) != 1 || m.marks[vipA][0] != original || m.lbs[vipA].uid != "" {
		t.Fatal("missing previous reservation", c.Status, m.marks)
	}
}

func TestMissingClaimDeploymentCannotBeReadopted(t *testing.T) {
	f, m := claimFixture(t)
	c := makeClaim(t, f, proposal("hold", f.get()))
	c.Finalizers = nil
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.restart()
	f.r.DeploymentUID = "replacement"
	old := c.Status
	for range 3 {
		c = attemptClaim(t, f, c)
	}
	if len(c.Finalizers) > 0 || c.Status != old || m.lbs[vipA].deploymentUID == "replacement" {
		t.Fatal("readopted damaged claim", c.Status)
	}
}

func TestOutagePrunesRemovedListenerMetrics(t *testing.T) {
	f, _ := claimFixture(t)
	f.r.metrics = new(controllerMetrics)
	f.r.Selector = map[string]string{"absent": "yes"}
	f.steps(5)
	if f.r.metrics.listeners.count(core.IPv4Protocol) != 1 {
		t.Fatal("missing initial metric")
	}
	f.r.Reader = failedAPIList{f.k, false}
	f.edit(func(s *core.Service) { s.Spec.Ports[0].Port++ })
	_ = f.step()
	if f.r.metrics.listeners.count(core.IPv4Protocol) != 0 {
		t.Fatal("still counted deleted port")
	}
}

func TestRollbackRetiringIsPublishedAgain(t *testing.T) {
	for _, clearIngress := range []bool{true, false} {
		f, m := claimFixture(t)
		f.steps(5)
		f.request(vipB)
		f.steps(3)
		checkpoint := f.get().Annotations[bindingKey]
		b, e := f.r.loadBinding(f.get())
		if e != nil || b.Families[core.IPv4Protocol].Retiring != vipA {
			t.Fatal("retiring fixture", checkpoint, e)
		}
		f.steps(4)
		f.request(vipA)
		f.steps(6)
		f.edit(func(s *core.Service) { s.Annotations[bindingKey] = checkpoint })
		if clearIngress {
			s := f.get()
			s.Status.LoadBalancer.Ingress = nil
			if e := f.k.Status().Update(f.ctx, s); e != nil {
				t.Fatal(e)
			}
		}
		f.restart()
		for range 5 {
			_ = f.step()
			if m.lbs[vipA].uid == "" || len(m.lbs[vipA].rules.Ports) == 0 || m.lbs[vipB].uid != "" {
				t.Fatal("retired a live publication", clearIngress)
			}
		}
		b, e = f.r.loadBinding(f.get())
		if e != nil || !b.Families[core.IPv4Protocol].confirms(f.get(), vipA) || !hasIngress(f.get(), vipA) {
			t.Fatal("failed to recover", e)
		}
	}
}

type changedRules struct {
	*claimStore
	conflict bool
	injected bool
}

func (m *changedRules) Commit(ctx context.Context, old, n incus.Snapshot, uid string) error {
	if !m.injected && m.conflict && n.VIP == vipA {
		m.injected = true
		return incus.ErrConflict
	}
	if err := m.claimStore.Commit(ctx, old, n, uid); err != nil {
		return err
	}
	if !m.injected && !m.conflict && n.VIP == vipB && len(n.Rules.Ports) > 0 {
		m.injected = true
		lb := m.lbs[vipB]
		lb.rules = incus.Rules{}
		m.lbs[vipB] = lb
	}
	return nil
}

func TestCandidateRulesLostBeforePublication(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	f.request(vipB)
	f.steps(1)
	store := &changedRules{claimStore: m}
	f.r.Store = store
	_ = f.step()
	if !store.injected || confirmedPublication(f.get(), vipB) || !hasIngress(f.get(), vipA) || len(m.lbs[vipA].rules.Ports) == 0 {
		t.Fatal("published a candidate without forwarding", store.injected)
	}
	f.restart()
	f.steps(6)
	f.status(true, vipB)
}

func TestCurrentConditionalWriteConflictPreservesPublication(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	f.r.Selector = map[string]string{"offline": "yes"}
	store := &changedRules{claimStore: m, conflict: true}
	f.r.Store = store
	_ = f.step()
	if !store.injected || !confirmedPublication(f.get(), vipA) || !hasIngress(f.get(), vipA) {
		t.Fatal("lost publication after write conflict", store.injected)
	}
	f.steps(2)
	if len(m.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("retry did not converge")
	}
}

func TestMoveAfterInterruptedAuthorizationUpdate(t *testing.T) {
	f, m := claimFixture(t)
	c := makeClaim(t, f, proposal("old", f.get()))
	f.edit(func(s *core.Service) {
		delete(s.Annotations, VIP4Annotation)
		s.Annotations[VIP4ClaimAnnotation] = c.Name
	})
	f.steps(5)
	c.Generation++
	c.Spec.ServiceRef.UID = ""
	if err := f.k.Update(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	m.after = func() {
		next := c.DeepCopy()
		next.Generation++
		next.Spec.VIP = vipB.String()
		if err := f.k.Update(f.ctx, next); err != nil {
			t.Fatal(err)
		}
	}
	c = attemptClaim(t, f, c)
	if c.Generation != 3 || c.Status.CurrentVIPGeneration != 1 || m.marks[vipA][0].Generation != 2 {
		t.Fatal("missed interrupted update", c.Status)
	}
	f.restart()
	for range 3 {
		c = attemptClaim(t, f, c)
	}
	if c.Status.Result != "Reserved" || c.Status.CurrentVIPGeneration != 2 || c.Status.CandidateVIP != vipB.String() {
		t.Fatal("lost effective generation", c.Status)
	}
	f.steps(6)
	c = runClaim(t, f, c, 3)
	if c.Status.CurrentVIP != vipB.String() || c.Status.CurrentVIPGeneration != 3 || len(m.marks[vipA]) != 0 {
		t.Fatal(c.Status)
	}
}

func TestPendingEndpointDoesNotReportSuccess(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	_ = makeClaim(t, f, explicit("endpoint", f.get()))
	f.edit(func(s *core.Service) {
		s.Spec.Ports[0].NodePort++
		s.Spec.Ports = append(s.Spec.Ports, core.ServicePort{Name: "udp", Protocol: "UDP", Port: 80, NodePort: 31082})
	})
	_ = f.step()
	if len(m.lbs[vipA].rules.Ports) != 1 || m.lbs[vipA].rules.Ports[0].Protocol != "udp" || !hasIngress(f.get(), vipA) || m.marks[vipA][0].InvalidationPending != "Unverified" {
		t.Fatal("missing UDP or pending TCP", m.lbs[vipA], m.marks[vipA])
	}
	for _, cond := range f.get().Status.Conditions {
		if cond.Type == syncCondition && cond.Status == "False" {
			return
		}
	}
	t.Fatal("reported sync success with a blocked TCP listener")
}

func TestFirstReserveStatusConflictAfterCommit(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := explicit("receipt", f.get())
	if err := f.k.Create(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	c = runClaim(t, f, c, 1)
	if c.Status.Reason != "CheckingRequest" || len(m.marks[vipA]) != 0 {
		t.Fatal(c.Status)
	}
	m.after = func() {
		other := c.DeepCopy()
		other.Labels = map[string]string{"label": "new"}
		if e := f.k.Update(f.ctx, other); e != nil {
			t.Fatal(e)
		}
	}
	c = attemptClaim(t, f, c)
	if c.Status.Result != "Pending" || len(m.marks[vipA]) != 1 {
		t.Fatal("missed conflict", c.Status)
	}
	f.restart()
	c = runClaim(t, f, c, 1)
	if c.Status.Result != "Reserved" {
		t.Fatal(c.Status)
	}
}

func TestReleaseReceiptAfterForeignSuccession(t *testing.T) {
	for _, residual := range []bool{false, true} {
		f, m := claimFixture(t)
		c := explicit("hold", f.get())
		c.Spec.RequireAllocated = false
		c.Spec.ServiceRef = nil
		c.Spec.Protocol = ""
		c.Spec.ServicePort = 0
		f.request(vipC)
		c = makeClaim(t, f, c)
		if c.Status.Result != "Reserved" {
			t.Fatal(c.Status)
		}
		c.Generation++
		c.Spec.RequestID = "release"
		c.Spec.Intent = "Release"
		if err := f.k.Update(f.ctx, c); err != nil {
			t.Fatal(err)
		}
		c = runClaim(t, f, c, 1)
		f.r.Client = cleanupStatusConflict{f.k}
		c = attemptClaim(t, f, c)
		if _, ok := m.lbs[vipA]; ok || c.Status.Reason != releasing {
			t.Fatal("missed released object", c.Status)
		}
		m.lbs[vipA] = storedLB{deploymentUID: "successor", namespace: "apps", name: "new", uid: "other"}
		if residual {
			m.marks[vipA] = []incus.Mark{{UID: string(c.UID), Generation: 1}}
		}
		f.restart()
		c = attemptClaim(t, f, c)
		if released(c) == residual || m.lbs[vipA].uid != "other" || residual && len(m.marks[vipA]) != 1 {
			t.Fatal("unsafe successor handling", c.Status)
		}
	}
}

func TestClaimDetectsMisrouteWithoutWaitingForResync(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("hold", f.get()))
	misroute(t, f, m)
	notified := false
	f.r.notify = func(_ context.Context, keys []string, _ client.ObjectKey) {
		notified = len(keys) == 1 && keys[0] == vipA.String()
	}
	c = attemptClaim(t, f, c)
	if !notified || c.Status.Result != "Invalidated" || len(m.lbs[vipA].rules.Ports) > 0 {
		t.Fatal("delayed misroute report", c.Status)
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

func TestRolledBackCurrentCannotReopenTransferredCandidate(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	old := f.get().Annotations[bindingKey]
	x := proposal("source", f.get())
	x.Spec.VIP = vipB.String()
	x = makeClaim(t, f, x)
	f.edit(func(s *core.Service) {
		delete(s.Annotations, VIP4Annotation)
		s.Annotations[VIP4ClaimAnnotation] = x.Name
	})
	f.steps(6)
	if err := f.k.Delete(f.ctx, x); err != nil {
		t.Fatal(err)
	}
	if _, err := f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(x)}); err != nil {
		t.Fatal(err)
	}
	y := makeClaim(t, f, proposal("destination", f.get()))
	f.edit(func(s *core.Service) {
		s.Annotations[VIP4ClaimAnnotation] = y.Name
		s.Spec.ExternalTrafficPolicy = core.ServiceExternalTrafficPolicyLocal
	})
	f.steps(4)
	if !confirmedPublication(f.get(), vipB) || m.lbs[vipA].uid == "" || len(m.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("candidate fixture")
	}
	y.Spec.ServiceRef.UID = "other"
	y.Generation++
	if err := f.k.Update(f.ctx, y); err != nil {
		t.Fatal(err)
	}
	y = runClaim(t, f, y, 2)
	if y.Status.Reason != "WaitingForCurrentService" {
		t.Fatal(y.Status)
	}
	f.edit(func(s *core.Service) {
		s.Annotations[bindingKey] = old
		s.Spec.ExternalTrafficPolicy = core.ServiceExternalTrafficPolicyCluster
	})
	f.restart()
	for range 4 {
		_ = f.step()
		if len(m.lbs[vipA].rules.Ports) != 0 {
			t.Fatal("reopened a transferred candidate")
		}
	}
}

type blockedDetach struct{ *claimStore }

func (s blockedDetach) Commit(ctx context.Context, old, n incus.Snapshot, uid string) error {
	if n.VIP == vipB {
		return context.DeadlineExceeded
	}
	return s.claimStore.Commit(ctx, old, n, uid)
}

func TestOrdinaryCleanupAfterForeignSuccession(t *testing.T) {
	for _, deleting := range []bool{true, false} {
		f, m := claimFixture(t)
		f.request(vipC)
		c := makeClaim(t, f, proposal("ordinary", nil))
		if deleting {
			if err := f.k.Delete(f.ctx, c); err != nil {
				t.Fatal(err)
			}
		} else {
			c.Generation++
			c.Spec.VIP = vipB.String()
			if err := f.k.Update(f.ctx, c); err != nil {
				t.Fatal(err)
			}
			c = runClaim(t, f, c, 1)
			if c.Status.RetiringVIP != vipA.String() {
				t.Fatal(c.Status)
			}
		}
		// The last mark was removed just before the old leader stopped.
		delete(m.marks, vipA)
		m.lbs[vipA] = storedLB{deploymentUID: "other", uid: "new", namespace: "ns", name: "other"}
		f.restart()
		if _, err := f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(c)}); err != nil {
			t.Fatal(err)
		}
		err := f.k.Get(f.ctx, client.ObjectKeyFromObject(c), c)
		if deleting && !apierrors.IsNotFound(err) || !deleting && (err != nil || c.Status.RetiringVIP != "") || m.lbs[vipA].uid != "new" {
			t.Fatal("ordinary cleanup incomplete", c.Status, err)
		}
	}
}

func TestReturnToRetiringAddressReusesObject(t *testing.T) {
	f, m := claimFixture(t)
	f.request(vipC)
	c := makeClaim(t, f, proposal("ordinary", nil))
	for _, ip := range []netip.Addr{vipB, vipA} {
		c.Generation++
		c.Spec.VIP = ip.String()
		if err := f.k.Update(f.ctx, c); err != nil {
			t.Fatal(err)
		}
		c = runClaim(t, f, c, 1)
		if len(m.marks[vipA]) != 1 || c.Status.CurrentVIP != ip.String() {
			t.Fatal("dropped latest target", c.Status)
		}
	}
	c = runClaim(t, f, c, 2)
	if len(m.lbs) != 1 || m.marks[vipA][0].Generation != 3 {
		t.Fatal(c.Status)
	}
}

func TestTransferWhileSwitchAwaitingCheckpoint(t *testing.T) {
	f, m := claimFixture(t)
	c := makeClaim(t, f, proposal("move", f.get()))
	f.edit(func(s *core.Service) {
		delete(s.Annotations, VIP4Annotation)
		s.Annotations[VIP4ClaimAnnotation] = c.Name
	})
	f.steps(5)
	c.Spec.VIP = vipB.String()
	c.Generation++
	if err := f.k.Update(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	c = runClaim(t, f, c, 1)
	f.steps(2)
	f.status(true, vipB)
	c.Spec.ServiceRef.UID = "next"
	c.Generation++
	if err := f.k.Update(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	f.restart()
	_ = f.step()
	if len(m.lbs[vipA].rules.Ports) == 0 || len(m.lbs[vipB].rules.Ports) != 0 {
		t.Fatal("lost confirmed old listener during transfer")
	}
}

type slowScan struct{ *claimStore }

func (m slowScan) Reservations(ctx context.Context, dep string) ([]incus.Reservation, error) {
	time.Sleep(1100 * time.Millisecond)
	return m.claimStore.Reservations(ctx, dep)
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
	if c.Status.Result != "Unknown" || c.Status.Reason != previous {
		t.Fatal("expired fallback write deadline", c.Status)
	}
}

func TestRepeatedMoveCannotReusePreviousClaimPublication(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	historical := f.get().Annotations[bindingKey]
	x := proposal("source", f.get())
	x.Spec.VIP = vipB.String()
	x = makeClaim(t, f, x)
	f.edit(func(s *core.Service) {
		delete(s.Annotations, VIP4Annotation)
		s.Annotations[VIP4ClaimAnnotation] = x.Name
	})
	f.steps(6)
	f.status(true, vipB)
	move := func(ip netip.Addr, rounds int) {
		x.Generation++
		x.Spec.VIP = ip.String()
		if err := f.k.Update(f.ctx, x); err != nil {
			t.Fatal(err)
		}
		x = runClaim(t, f, x, rounds)
	}
	f.edit(func(s *core.Service) {
		delete(s.Annotations, VIP4ClaimAnnotation)
		s.Annotations[VIP4Annotation] = vipA.String()
		s.Spec.ExternalTrafficPolicy = core.ServiceExternalTrafficPolicyLocal
	})
	move(vipA, 3)
	f.steps(4)
	if !confirmedPublication(f.get(), vipB) || m.lbs[vipA].uid == "" || len(m.lbs[vipA].rules.Ports) > 0 {
		t.Fatal("expected unpublished candidate A", x.Status)
	}
	f.edit(func(s *core.Service) {
		s.Annotations[bindingKey] = historical
		delete(s.Annotations, VIP4Annotation)
		s.Annotations[VIP4ClaimAnnotation] = x.Name
	})
	move(vipB, 1)
	if x.Status.CurrentVIP != vipA.String() || x.Status.CandidateVIP != vipB.String() {
		t.Fatal("unexpected move", x.Status)
	}
	x.Spec.ServiceRef.UID = "next"
	x.Generation++
	if err := f.k.Update(f.ctx, x); err != nil {
		t.Fatal(err)
	}
	f.edit(func(s *core.Service) { s.Spec.ExternalTrafficPolicy = core.ServiceExternalTrafficPolicyCluster })
	f.restart()
	for range 3 {
		_ = f.step()
		if len(m.lbs[vipA].rules.Ports) > 0 {
			t.Fatal("old B publication authorized a new A allocation")
		}
	}
}

func TestRestoringCurrentDoesNotInventClaimSource(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := proposal("move", f.get())
	c.Spec.VIP = vipB.String()
	c = makeClaim(t, f, c)
	c.Spec.VIP = vipA.String()
	c.Generation++
	if err := f.k.Update(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	f.edit(func(s *core.Service) {
		delete(s.Annotations, VIP4Annotation)
		s.Annotations[VIP4ClaimAnnotation] = c.Name
	})
	s := f.get()
	s.Status.Conditions = nil
	if err := f.k.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	f.restart()
	f.steps(2)
	records, sources := readPublications(f.get())
	if records[core.IPv4Protocol] != vipA || len(m.marks[vipA]) != 0 {
		t.Fatal("current publication fixture")
	}
	if sources[vipA].uid != "" || sources[vipA].generation != 0 {
		t.Fatal("invented Claim evidence for a restored Current", sources[vipA])
	}
}
