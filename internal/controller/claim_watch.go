package controller

import (
	"context"
	"net/netip"
	"sync"
	"time"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const interestIndex = lbapi.Group + "/interest"

func (r *Reconciler) interests(obj client.Object) []string {
	s := obj.(*core.Service)
	if !Managed(s, r.WatchNamespaces) {
		return nil
	}
	out := []string{"service/" + s.Namespace + "/" + s.Name}
	for _, family := range []core.IPFamily{core.IPv4Protocol, core.IPv6Protocol} {
		if name := s.Annotations[claimKey(family)]; name != "" {
			out = append(out, "claim/"+name)
		}
		if a, e := netip.ParseAddr(s.Annotations[directKey(family)]); e == nil {
			out = append(out, a.String())
		}
	}
	if b, e := r.loadBinding(s); b != nil && e == nil {
		for _, fb := range b.Families {
			for _, a := range fb.addresses() {
				out = append(out, a.String())
			}
		}
	}
	return out
}
func claimKeys(obj any) ([]string, error) {
	if t, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = t.Obj
	}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil, nil
	}
	var c claim
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &c); err != nil {
		return nil, err
	}
	out := []string{"claim/" + c.Name}
	if ref := c.Spec.ServiceRef; ref != nil {
		out = append(out, "service/"+ref.Namespace+"/"+ref.Name)
	}
	for _, raw := range []string{c.Spec.VIP, c.Status.CurrentVIP, c.Status.CandidateVIP, c.Status.RetiringVIP} {
		if a, e := netip.ParseAddr(raw); e == nil {
			out = append(out, a.String())
		}
	}
	return out, nil
}
func (r *Reconciler) startClaimWatch(ctx context.Context, m ctrl.Manager, add func(ctrl.Request)) error {
	if e := m.GetFieldIndexer().IndexField(ctx, &core.Service{}, interestIndex, r.interests); e != nil {
		return e
	}
	d, e := dynamic.NewForConfig(m.GetConfig())
	if e != nil {
		return e
	}
	inf := dynamicinformer.NewDynamicSharedInformerFactory(d, 0).ForResource(lbapi.GroupVersion.WithResource(lbapi.VIPReservationClaimResource)).Informer()
	if e := inf.AddIndexers(cache.Indexers{interestIndex: claimKeys}); e != nil {
		return e
	}
	r.watch = inf
	r.earlyReleases = new(sync.Map)
	r.notify = func(ctx context.Context, keys []string, skip client.ObjectKey) {
		for _, key := range keys {
			list, _ := inf.GetIndexer().ByIndex(interestIndex, key)
			for _, o := range list {
				add(ctrl.Request{NamespacedName: client.ObjectKey{Name: o.(*unstructured.Unstructured).GetName()}})
			}
			var svcs core.ServiceList
			if err := r.Client.List(ctx, &svcs, client.MatchingFields{interestIndex: key}); err != nil {
				continue
			}
			for i := range svcs.Items {
				k := client.ObjectKeyFromObject(&svcs.Items[i])
				if k != skip {
					add(ctrl.Request{NamespacedName: k})
				}
			}
		}
	}
	wake := func(o any) { keys, _ := claimKeys(o); r.notify(ctx, keys, client.ObjectKey{}) }
	if _, e := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: wake, DeleteFunc: wake, UpdateFunc: func(a, b any) { r.observeIntent(a, b); wake(a); wake(b) }}); e != nil {
		return e
	}
	go inf.Run(ctx.Done())
	go func() {
		if cache.WaitForCacheSync(ctx.Done(), inf.HasSynced) {
			add(ctrl.Request{})
		}
	}()
	return nil
}

// On LIST failure use the watch only to find names. A direct GET is
// required even for stop evidence. Never use this partial set to allocate.
func (r *Reconciler) readStopHints(ctx context.Context, ip netip.Addr, hint *claim) claimSet {
	set := claimSet{}
	if hint != nil && address(hint.Spec.VIP) == ip {
		set[hint.Name] = hint
	}
	if r.watch != nil {
		objects, _ := r.watch.GetIndexer().ByIndex(interestIndex, ip.String())
		for _, obj := range objects {
			u, ok := obj.(*unstructured.Unstructured)
			if !ok || set[u.GetName()] != nil || ctx.Err() != nil {
				continue
			}
			var c claim
			if err := r.Reader.Get(ctx, client.ObjectKey{Name: u.GetName()}, &c); err == nil &&
				c.UID != "" && c.UID == u.GetUID() && c.Generation > 0 && address(c.Spec.VIP) == ip && r.scope(&c) {
				set[c.Name] = &c
			}
		}
	}
	return set
}

func (r *Reconciler) listClaims(ctx context.Context) (claimSet, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var list lbapi.VIPReservationClaimList
	if err := r.Reader.List(ctx, &list); err != nil {
		return nil, err
	}
	set := claimSet{}
	for i := range list.Items {
		c := &list.Items[i]
		set[c.Name] = c
	}
	return set, nil
}

// An observed intent transition proves that this Release had not begun.
// A relist of an empty status alone cannot distinguish a lost receipt.
func (r *Reconciler) observeIntent(old, next any) {
	a := old.(*unstructured.Unstructured)
	b := next.(*unstructured.Unstructured)
	before, _, _ := unstructured.NestedString(a.Object, "spec", "intent")
	after, _, _ := unstructured.NestedString(b.Object, "spec", "intent")
	result, _, _ := unstructured.NestedString(b.Object, "status", "result")
	if result != "" {
		// A direct read can beat the watch. Its own history warning is
		// neither release progress nor evidence of an intent transition.
		if result == lbapi.ResultUnknown && after == lbapi.IntentRelease {
			var c claim
			if runtime.DefaultUnstructuredConverter.FromUnstructured(b.Object, &c) == nil &&
				c.Status.Reason == lbapi.ReasonReleaseHistoryUnknown && sameRound(&c) {
				return
			}
		}
		r.earlyReleases.Delete(b.GetUID())
		return
	}
	for _, field := range b.GetManagedFields() {
		if field.Subresource == "status" {
			r.earlyReleases.Delete(b.GetUID())
			return
		}
	}
	if before == lbapi.IntentReserve && after == lbapi.IntentRelease && a.GetUID() == b.GetUID() && a.GetGeneration()+1 == b.GetGeneration() {
		id, _, _ := unstructured.NestedString(b.Object, "spec", "requestID")
		r.earlyReleases.Store(b.GetUID(), id)
	}
}
