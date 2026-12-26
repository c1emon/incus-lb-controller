package controller

import (
	"context"
	"net/netip"
	"slices"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	core "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestEnqueueOnlyWaitersForReleasedVIP(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(4)
	published := f.get()
	if got := f.r.waitingVIPs(published); len(got) != 0 {
		t.Fatalf("fully published Service indexed as waiting for %v", got)
	}
	request := func(name, vip string) *core.Service {
		s := published.DeepCopy()
		s.Name = name
		s.ResourceVersion = ""
		s.Status = core.ServiceStatus{}
		s.Spec.IPFamilies = []core.IPFamily{core.IPv6Protocol}
		delete(s.Annotations, lbapi.VIP4Annotation)
		s.Annotations[lbapi.VIP6Annotation] = vip
		return s
	}
	owner := request("owner", vip6.String())
	want := request("owner", "2001:0db8:0000::40")
	want.Namespace = "backend"
	outside := request("waiting-outside", vip6.String())
	outside.Namespace = "outside"
	f.r.WatchNamespaces = []string{owner.Namespace, want.Namespace}
	other := request("unrelated", vip6.Next().String())
	restricted := request("restricted", vip6.String())
	restricted.Spec.LoadBalancerSourceRanges = []string{"2001:db8:1::/64"}
	foreign := request("foreign-class", vip6.String())
	foreign.Spec.LoadBalancerClass = nil
	f.r.Client = fake.NewClientBuilder().WithScheme(f.k.Scheme()).
		WithIndex(&core.Service{}, waitingVIPIndex, f.r.waitingVIPs).
		WithObjects(owner, want, outside, other, restricted, foreign).Build()
	var requests []client.ObjectKey
	f.r.enqueueVIPWaiters(f.ctx, client.ObjectKeyFromObject(owner), vip6, func(req ctrl.Request) {
		requests = append(requests, req.NamespacedName)
	})
	if !slices.Equal(requests, []client.ObjectKey{client.ObjectKeyFromObject(want)}) {
		t.Fatalf("unexpected release notifications: %v", requests)
	}
}

func TestNotifyAfterRetirement(t *testing.T) {
	f := newReconcileFixture(t)
	var released []netip.Addr
	f.r.vipReleased = func(_ context.Context, _ client.ObjectKey, addr netip.Addr) {
		released = append(released, addr)
	}
	f.steps(4)
	f.request(vipB)
	f.store.deleteFailure = vipA
	for range 5 {
		_ = f.step()
	}
	f.status(true, vipB)
	if len(released) != 0 {
		t.Fatalf("release before successful retirement: %v", released)
	}
	f.store.deleteFailure = netip.Addr{}
	f.steps(3)
	if !slices.Equal(released, []netip.Addr{vipA}) {
		t.Fatalf("unexpected release after retirement: %v", released)
	}
}
