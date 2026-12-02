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
	run := newReconcilePass(r, s, b)
	if leaving {
		return run.finish(ctx, run.cleanup(ctx), true)
	}

	run.request, err = RequestedVIPs(s, r.Allowed)
	if err != nil {
		r.warn(s, "InvalidVIPRequest", err.Error())
		run.request = nil
	}
	portErr := ValidatePorts(s)
	restricted := len(s.Spec.LoadBalancerSourceRanges) > 0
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
	// Publication is a durable commit point even if the leader exited before
	// rotating these slots. Record it before any operation can change ingress.
	for _, fb := range run.b.Families {
		if hasIngress(s, fb.Candidate) {
			fb.Retiring, fb.Current, fb.Candidate = fb.Current, fb.Candidate, netip.Addr{}
		}
	}
	if !restricted && portErr == nil {
		for f, want := range run.request {
			fb := run.b.Families[f]
			if fb == nil {
				run.b.Families[f] = &familyBinding{Candidate: want}
				continue
			}
			if want != fb.Current && !fb.Candidate.IsValid() && !fb.Retiring.IsValid() {
				fb.Candidate = want
			}
		}
	}
	changed, err := run.saveBinding(ctx)
	if err != nil || changed {
		return ctrl.Result{RequeueAfter: time.Millisecond}, err
	}
	if restricted || portErr != nil {
		return run.finish(ctx, run.disable(ctx), false)
	}
	return run.finish(ctx, run.reconcileFamilies(ctx), false)
}

type reconcilePass struct {
	*Reconciler
	s         *corev1.Service
	b         *binding
	request   map[corev1.IPFamily]netip.Addr
	tracked   map[netip.Addr]bool
	published map[corev1.IPFamily]netip.Addr
}

func newReconcilePass(r *Reconciler, s *corev1.Service, b *binding) *reconcilePass {
	p := &reconcilePass{Reconciler: r, s: s, b: b, tracked: map[netip.Addr]bool{}, published: map[corev1.IPFamily]netip.Addr{}}
	if b != nil {
		for f, fb := range b.Families {
			for _, addr := range fb.addresses() {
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

func (p *reconcilePass) removeFamily(ctx context.Context, f corev1.IPFamily, fb *familyBinding) error {
	var result error
	for _, addr := range fb.addresses() {
		if err := p.Store.Delete(ctx, p.b.UID, addr); err != nil {
			result = errors.Join(result, p.failure(f, addr, err))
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
		result = errors.Join(result, p.reconcileFamily(ctx, f, fb, want, rules))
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

func (p *reconcilePass) reconcileFamily(ctx context.Context, f corev1.IPFamily, fb *familyBinding, want netip.Addr, rules incus.Rules) error {
	var currentErr error
	if fb.Current.IsValid() {
		currentErr = p.ensure(ctx, f, fb.Current, rules)
		if currentErr == nil {
			p.published[f] = fb.Current
		}
	}
	if fb.Retiring.IsValid() {
		if currentErr != nil && !errors.Is(currentErr, incus.ErrConflict) && !errors.Is(currentErr, incus.ErrNotFound) {
			return currentErr
		}
		if err := p.Store.Delete(ctx, p.b.UID, fb.Retiring); err != nil {
			return errors.Join(currentErr, p.failure(f, fb.Retiring, err))
		}
		fb.Retiring = netip.Addr{}
		return currentErr
	}
	if !fb.Candidate.IsValid() {
		return currentErr
	}
	if want != fb.Candidate {
		if !want.IsValid() {
			return currentErr
		}
		if err := p.Store.Delete(ctx, p.b.UID, fb.Candidate); err != nil {
			return errors.Join(currentErr, p.failure(f, fb.Candidate, err))
		}
		fb.Candidate = netip.Addr{}
		if !fb.Current.IsValid() {
			fb.Candidate = want
		}
		return currentErr
	}
	candidateErr := p.ensure(ctx, f, fb.Candidate, rules)
	if candidateErr == nil && (!fb.Current.IsValid() || len(rules.Ports) > 0) {
		p.published[f] = fb.Candidate
	}
	return errors.Join(currentErr, candidateErr)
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
		condition := metav1.Condition{Type: requestCondition, ObservedGeneration: s.Generation, Status: metav1.ConditionFalse, Reason: "RequestPending", Message: "Requested VIPs are not all published"}
		if ok {
			condition.Status = metav1.ConditionTrue
			condition.Reason = "Satisfied"
			condition.Message = "All requested VIPs are published"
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
	return ctrl.Result{RequeueAfter: time.Minute}, nil
}
