package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type LBStore interface {
	Owns(context.Context, string, netip.Addr) (bool, error)
	OwnedVIPs(context.Context, string) ([]netip.Addr, error)
	ObservedVIPs(context.Context, string) ([]netip.Addr, error)
	Subnets(context.Context) (map[bool]netip.Prefix, error)
	Ensure(context.Context, string, netip.Addr, incus.Rules) error
	Disable(context.Context, string, netip.Addr) error
	Delete(context.Context, string, netip.Addr) error
}

type Reconciler struct {
	Client                                client.Client
	Reader                                client.Reader
	Recorder                              events.EventRecorder
	Endpoint, Project, Network, Namespace string
	Allowed                               []netip.Prefix
	Selector                              map[string]string
	Store                                 LBStore
	DriftInterval                         time.Duration // Zero uses the one-minute drift check.
}

func (r *Reconciler) warn(s *corev1.Service, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Eventf(s, nil, corev1.EventTypeWarning, reason, "Reconcile", "%s", message)
	}
}

// A direct Service read and resourceVersion-guarded writes prevent an older
// request from publishing a candidate after an annotation or policy change.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Namespace != r.Namespace {
		return ctrl.Result{}, nil
	}
	s := new(corev1.Service)
	if err := r.Reader.Get(ctx, req.NamespacedName, s); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	b, err := r.loadBinding(s)
	if err != nil {
		r.warn(s, "InvalidBinding", err.Error())
		return ctrl.Result{}, err
	}
	leaving := !s.DeletionTimestamp.IsZero() || !Managed(s, r.Namespace)
	if leaving && b == nil {
		// A rejected declaration can have a Condition without ever having
		// reserved an address. On exit only remove the Condition we own.
		if meta.RemoveStatusCondition(&s.Status.Conditions, requestCondition) {
			return ctrl.Result{}, r.Client.Status().Update(ctx, s)
		}
		return ctrl.Result{}, nil
	}
	if s.UID == "" {
		return ctrl.Result{}, errors.New("missing Service UID")
	}
	portErr := ValidatePorts(s)
	restricted := len(s.Spec.LoadBalancerSourceRanges) > 0
	shutdown := leaving || restricted || portErr != nil
	var recovered bool
	if b != nil {
		recovered, err = r.recoverPublished(ctx, s, b)
	}
	run := newReconcilePass(r, s, b)
	if b != nil && !shutdown && !recovered && err == nil && !b.InventoryPending {
		observed, scanErr := r.Store.ObservedVIPs(ctx, b.UID)
		if scanErr != nil {
			r.warn(s, "InventoryScanFailed", scanErr.Error())
		} else {
			for _, addr := range observed {
				fb := b.Families[addressFamily(addr)]
				if r.allowedAddress(addr) && (fb == nil || !slices.Contains(fb.addresses(), addr)) {
					b.InventoryPending = true
					break
				}
			}
		}
	}
	if b != nil && (shutdown || recovered || err != nil || b.InventoryPending) {
		inventoryErr := run.discoverUnrecorded(ctx)
		if inventoryErr == nil {
			b.InventoryPending = len(run.unrecorded) != 0
		}
		err = errors.Join(err, inventoryErr)
		if err == nil && recovered {
			_, err = run.saveBinding(ctx)
		}
		if (err != nil || recovered) && shutdown {
			err = errors.Join(err, run.disableForRecovery(ctx))
		}
		if err != nil {
			r.warn(s, "BindingRecoveryFailed", err.Error())
			return ctrl.Result{}, err
		}
		if recovered {
			return ctrl.Result{RequeueAfter: time.Millisecond}, nil
		}
	}
	if leaving {
		if err := run.reconcileUnrecorded(ctx, true, false); err != nil {
			return ctrl.Result{}, errors.Join(err, run.disableForRecovery(ctx))
		}
		return run.finish(ctx, run.cleanup(ctx), true)
	}

	run.request, err = RequestedVIPs(s, r.Allowed)
	if err != nil {
		r.warn(s, "InvalidVIPRequest", err.Error())
		run.request = nil
	}
	if restricted {
		r.warn(s, "UnsupportedLoadBalancerSourceRanges", "spec.loadBalancerSourceRanges prevents opening listeners")
	}
	if portErr != nil {
		r.warn(s, "InvalidPorts", portErr.Error())
	}
	if b == nil && (run.request == nil || restricted || portErr != nil) {
		return run.finish(ctx, nil, false)
	}
	if b == nil {
		run.b = &binding{UID: string(s.UID), Endpoint: r.Endpoint, Project: r.Project, Network: r.Network, Families: make(map[corev1.IPFamily]*familyBinding)}
	}
	unrecordedErr := run.reconcileUnrecorded(ctx, false, shutdown)
	// Publication is a durable commit point even if the leader exited before
	// rotating these slots. Record it before any operation can change ingress.
	for _, fb := range run.b.Families {
		if hasIngress(s, fb.Candidate) && !fb.externalCandidate(s) {
			fb.Retiring, fb.Current, fb.Candidate = fb.Current, fb.Candidate, netip.Addr{}
			fb.PreexistingIngress = false
		}
	}
	if !restricted && portErr == nil {
		for f, want := range run.request {
			fb := run.b.Families[f]
			if fb == nil {
				fb = &familyBinding{}
				run.b.Families[f] = fb
			}
			if want != fb.Current && !fb.Candidate.IsValid() && !fb.Retiring.IsValid() {
				fb.reserve(s, want)
			}
		}
	}
	changed, err := run.saveBinding(ctx)
	if err != nil || changed {
		if shutdown {
			// Closing owned listeners does not depend on publishing the
			// candidate-to-current checkpoint or any Service metadata write.
			err = errors.Join(err, newReconcilePass(r, s, run.b).disable(ctx))
		}
		return ctrl.Result{RequeueAfter: time.Millisecond}, errors.Join(err, unrecordedErr)
	}
	if restricted || portErr != nil {
		return run.finish(ctx, errors.Join(unrecordedErr, run.disable(ctx)), false)
	}
	return run.finish(ctx, errors.Join(unrecordedErr, run.reconcileFamilies(ctx)), false)
}

type reconcilePass struct {
	*Reconciler
	s              *corev1.Service
	b              *binding
	request        map[corev1.IPFamily]netip.Addr
	tracked        map[netip.Addr]bool
	published      map[corev1.IPFamily]netip.Addr
	unrecorded     []netip.Addr
	blockCandidate map[corev1.IPFamily]bool
}

func newReconcilePass(r *Reconciler, s *corev1.Service, b *binding) *reconcilePass {
	p := &reconcilePass{Reconciler: r, s: s, b: b, tracked: map[netip.Addr]bool{}, published: map[corev1.IPFamily]netip.Addr{}}
	if b != nil {
		for f, fb := range b.Families {
			for _, addr := range fb.addresses() {
				if addr == fb.Candidate && fb.externalCandidate(s) || addr == fb.Retiring && fb.externalRetiring {
					continue
				}
				p.tracked[addr] = true
				if hasIngress(s, addr) {
					p.published[f] = addr
				}
			}
		}
	}
	return p
}

func (p *reconcilePass) saveBinding(ctx context.Context) (bool, error) {
	if p.b == nil {
		return false, nil
	}
	s := p.s
	if len(p.b.Families) == 0 {
		delete(s.Annotations, bindingKey)
		s.Finalizers = slices.DeleteFunc(s.Finalizers, func(f string) bool { return f == Finalizer })
	} else {
		blob, err := json.Marshal(p.b)
		if err != nil {
			return false, err
		}
		if s.Annotations[bindingKey] == string(blob) {
			return false, nil
		}
		if s.Annotations == nil {
			s.Annotations = map[string]string{}
		}
		s.Annotations[bindingKey] = string(blob)
		if !slices.Contains(s.Finalizers, Finalizer) {
			s.Finalizers = append(s.Finalizers, Finalizer)
		}
	}
	return true, p.Client.Update(ctx, s)
}

func (p *reconcilePass) failure(f corev1.IPFamily, addr netip.Addr, err error) error {
	reason := "IncusOperationFailed"
	if errors.Is(err, incus.ErrConflict) {
		reason = "VIPConflict"
	}
	failure := fmt.Errorf("%s VIP %s: %w", f, addr, err)
	p.warn(p.s, reason, failure.Error())
	return failure
}

// Retired addresses must stop forwarding even if deletion fails. Both
// operations independently re-read ownership, including after an ambiguous
// delete response. Keep the binding and retry until deletion is confirmed.
func (p *reconcilePass) retire(ctx context.Context, f corev1.IPFamily, addr netip.Addr) error {
	if err := p.Store.Delete(ctx, p.b.UID, addr); err != nil {
		return errors.Join(p.failure(f, addr, err), p.disableAddress(ctx, f, addr))
	}
	return nil
}

func (p *reconcilePass) removeFamily(ctx context.Context, f corev1.IPFamily, fb *familyBinding) error {
	var result error
	for _, addr := range fb.addresses() {
		if err := p.retire(ctx, f, addr); err != nil {
			result = errors.Join(result, err)
		} else if p.published[f] == addr {
			delete(p.published, f)
		}
	}
	if result == nil {
		delete(p.b.Families, f)
	}
	return result
}

func (p *reconcilePass) cleanup(ctx context.Context) error {
	var result error
	for f, fb := range p.b.Families {
		result = errors.Join(result, p.removeFamily(ctx, f, fb))
	}
	return result
}

func (p *reconcilePass) disable(ctx context.Context) error {
	var result error
	for f, fb := range p.b.Families {
		if p.request != nil && !p.request[f].IsValid() {
			result = errors.Join(result, p.removeFamily(ctx, f, fb))
			continue
		}
		for _, addr := range fb.addresses() {
			result = errors.Join(result, p.disableAddress(ctx, f, addr))
		}
	}
	return result
}

// When the recorded and published addresses cannot be reconciled, both
// sources still identify potential listeners. Disable rechecks ownership for
// each address; keep the annotation, status, and finalizer intact for recovery.
func (p *reconcilePass) disableForRecovery(ctx context.Context) error {
	result := p.disable(ctx)
	for _, addr := range p.unrecorded {
		result = errors.Join(result, p.disableAddress(ctx, addressFamily(addr), addr))
	}
	for _, entry := range p.s.Status.LoadBalancer.Ingress {
		addr := ingressAddr(entry)
		if p.tracked[addr] || !p.allowedAddress(addr) {
			continue
		}
		family := corev1.IPv6Protocol
		if addr.Is4() {
			family = corev1.IPv4Protocol
		}
		result = errors.Join(result, p.disableAddress(ctx, family, addr))
	}
	return result
}

// Disable only verified, owned objects. An absent or foreign address already
// satisfies the shutdown request. Keep its binding for subsequent recovery.
func (p *reconcilePass) disableAddress(ctx context.Context, f corev1.IPFamily, addr netip.Addr) error {
	err := p.Store.Disable(ctx, p.b.UID, addr)
	if errors.Is(err, incus.ErrNotFound) || errors.Is(err, incus.ErrConflict) {
		if p.published[f] == addr {
			delete(p.published, f)
		}
		if errors.Is(err, incus.ErrConflict) {
			p.failure(f, addr, err)
		}
		return nil
	}
	if err != nil {
		return p.failure(f, addr, err)
	}
	return nil
}

func (p *reconcilePass) reconcileFamilies(ctx context.Context) error {
	var nodes corev1.NodeList
	var endpoints discoveryv1.EndpointSliceList
	subnets, readErr := p.Store.Subnets(ctx)
	if readErr == nil {
		readErr = p.Client.List(ctx, &nodes, client.MatchingLabels(p.Selector))
	}
	if readErr == nil && p.s.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyLocal {
		readErr = p.Client.List(ctx, &endpoints, client.InNamespace(p.s.Namespace), client.MatchingLabels{discoveryv1.LabelServiceName: p.s.Name})
	}
	var result error
	for f, fb := range p.b.Families {
		want := p.request[f]
		if p.request != nil && !want.IsValid() {
			result = errors.Join(result, p.removeFamily(ctx, f, fb))
			continue
		}
		// An invalid declaration cannot authorize an unpublished listener.
		// Closing it requires ownership only, even if discovery failed.
		if p.request == nil && fb.Candidate.IsValid() {
			result = errors.Join(result, p.disableAddress(ctx, f, fb.Candidate))
		}
		// Retirement and cancellation depend only on recorded ownership. A
		// failed discovery read must not keep obsolete forwarding active.
		retired := fb.Retiring
		superseded := fb.Candidate.IsValid() && want.IsValid() && want != fb.Candidate
		if superseded {
			retired = fb.Candidate
		}
		if retired.IsValid() {
			if err := p.retire(ctx, f, retired); err != nil {
				result = errors.Join(result, err)
			} else if superseded {
				fb.Candidate = netip.Addr{}
				fb.PreexistingIngress = false
				if !fb.Current.IsValid() {
					fb.reserve(p.s, want)
				}
			} else {
				fb.Retiring = netip.Addr{}
			}
		}
		address := fb.addresses()[0]
		subnet := subnets[address.Is4()]
		if readErr != nil {
			result = errors.Join(result, p.failure(f, address, readErr))
			continue
		}
		if !subnet.IsValid() {
			result = errors.Join(result, p.failure(f, address, errors.New("missing OVN business subnet")))
			continue
		}
		rules, warnings := DesiredRules(p.s, f, subnet, p.Selector, nodes.Items, endpoints.Items)
		for _, warning := range warnings {
			p.warn(p.s, "NodeAddressMismatch", fmt.Sprintf("%s VIP %s: %s", f, address, warning))
		}
		if fb.Current.IsValid() {
			if err := p.ensure(ctx, f, fb.Current, rules); err != nil {
				result = errors.Join(result, err)
			} else {
				p.published[f] = fb.Current
			}
		}
		// A replacement for a superseded reservation is persisted by finish
		// before the next pass can open it.
		if !p.blockCandidate[f] && !retired.IsValid() && fb.Candidate.IsValid() && fb.Candidate == want {
			if err := p.ensure(ctx, f, fb.Candidate, rules); err != nil {
				result = errors.Join(result, err)
			} else if !fb.Current.IsValid() || len(rules.Ports) > 0 {
				p.published[f] = fb.Candidate
				p.tracked[fb.Candidate] = true
				fb.PreexistingIngress = false
			}
		}
	}
	return result
}

func (p *reconcilePass) ensure(ctx context.Context, f corev1.IPFamily, addr netip.Addr, rules incus.Rules) error {
	if err := p.Store.Ensure(ctx, p.b.UID, addr, rules); err != nil {
		if (errors.Is(err, incus.ErrConflict) || errors.Is(err, incus.ErrNotFound)) && p.published[f] == addr {
			delete(p.published, f)
		}
		return p.failure(f, addr, err)
	}
	if len(rules.Ports) == 0 {
		p.warn(p.s, "NoEligibleBackends", fmt.Sprintf("%s VIP %s has no eligible backends", f, addr))
	}
	return nil
}

func (p *reconcilePass) finish(ctx context.Context, workErr error, leaving bool) (ctrl.Result, error) {
	s := p.s
	before := s.Status.DeepCopy()
	proxy := corev1.LoadBalancerIPModeProxy
	var ingress []corev1.LoadBalancerIngress
	order := slices.Clone(s.Spec.IPFamilies)
	for _, f := range []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol} {
		if !slices.Contains(order, f) {
			order = append(order, f)
		}
	}
	for _, f := range order {
		if addr := p.published[f]; addr.IsValid() {
			entry := corev1.LoadBalancerIngress{IP: addr.String(), IPMode: &proxy}
			for _, old := range before.LoadBalancer.Ingress {
				if ingressAddr(old) == addr {
					entry = old
					entry.IPMode = &proxy
					break
				}
			}
			ingress = append(ingress, entry)
		}
	}
	for _, old := range before.LoadBalancer.Ingress {
		if !p.tracked[ingressAddr(old)] {
			ingress = append(ingress, old)
		}
	}
	s.Status.LoadBalancer.Ingress = ingress
	if leaving {
		meta.RemoveStatusCondition(&s.Status.Conditions, requestCondition)
	} else {
		ok := len(p.request) > 0
		for f, want := range p.request {
			ok = ok && p.published[f] == want
		}
		condition := metav1.Condition{Type: requestCondition, ObservedGeneration: s.Generation, Status: metav1.ConditionFalse, Reason: "RequestPending", Message: pendingMessage}
		if ok {
			condition.Status = metav1.ConditionTrue
			condition.Reason = "Satisfied"
			condition.Message = satisfiedMessage
		}
		// Record only our selected addresses, excluding preserved foreign ingress.
		// The status subresource commits these records together with ingress, even
		// when the next metadata checkpoint conflicts or the leader exits.
		for _, f := range order {
			if addr := p.published[f]; addr.IsValid() {
				condition.Message += "\n" + publicationLine(addr)
			}
		}
		meta.SetStatusCondition(&s.Status.Conditions, condition)
	}
	statusChanged := !apiequality.Semantic.DeepEqual(before, &s.Status)
	if statusChanged {
		// ResourceVersion covers the direct Service read, including its request,
		// policy and all status fields. On conflict the next pass recomputes.
		if err := p.Client.Status().Update(ctx, s); err != nil {
			return ctrl.Result{}, errors.Join(workErr, err)
		}
	}
	changed, err := p.saveBinding(ctx)
	if err != nil || workErr != nil {
		return ctrl.Result{}, errors.Join(workErr, err)
	}
	if leaving {
		return ctrl.Result{}, nil
	}
	if changed || statusChanged {
		return ctrl.Result{RequeueAfter: time.Millisecond}, nil
	}
	interval := p.DriftInterval
	if interval <= 0 {
		interval = time.Minute
	}
	return ctrl.Result{RequeueAfter: interval}, nil
}
