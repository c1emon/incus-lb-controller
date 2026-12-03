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
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type LBStore interface {
	reservationStore
	Owns(context.Context, string, netip.Addr) (bool, error)
	OwnsReservation(context.Context, incus.Reservation) (bool, error)
	EnsureReservation(context.Context, incus.Reservation, incus.Rules) error
	UpdateReservation(context.Context, incus.Reservation, incus.Rules) error
	OwnedVIPs(context.Context, string) ([]netip.Addr, error)
	ObservedVIPs(context.Context, string) ([]netip.Addr, error)
	ObservedReservations(context.Context, incus.ServiceOwner) ([]netip.Addr, error)
	Subnets(context.Context) (map[bool]netip.Prefix, error)
	Ensure(context.Context, incus.ServiceOwner, netip.Addr, incus.Rules) error
	UpdateOwned(context.Context, string, netip.Addr, incus.Rules) error
	Disable(context.Context, string, netip.Addr) error
	DisableReservation(context.Context, incus.Reservation) error
	Delete(context.Context, string, netip.Addr) error
}

type Reconciler struct {
	Client                                client.Client
	Reader                                client.Reader
	Recorder                              events.EventRecorder
	Endpoint, Project, Network, Namespace string
	DeploymentUID                         string
	Allowed                               []netip.Prefix
	Selector                              map[string]string
	Store                                 LBStore
	DriftInterval                         time.Duration // Zero uses the one-minute drift check.
	vipReleased                           func(context.Context, client.ObjectKey, netip.Addr)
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
	// A namespace-only key schedules orphan collection on the leader's
	// Service queue, including when the watched namespace has no Services.
	if req.Name == "" {
		if err := r.collectReservations(ctx); err != nil && ctx.Err() == nil {
			ctrl.LoggerFrom(ctx).Error(err, "recover Service reservations")
		}
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}
	s := new(corev1.Service)
	if err := r.Reader.Get(ctx, req.NamespacedName, s); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	result, err := r.reconcileService(ctx, s)
	if err != nil {
		err = r.reportSyncError(ctx, s, err)
	}
	return result, err
}

func (r *Reconciler) reconcileService(ctx context.Context, s *corev1.Service) (ctrl.Result, error) {
	leaving := !s.DeletionTimestamp.IsZero() || !Managed(s, r.Namespace)
	portErr := ValidatePorts(s)
	restricted := len(s.Spec.LoadBalancerSourceRanges) > 0
	shutdown := restricted || portErr != nil
	const sourceRangesReason = "UnsupportedLoadBalancerSourceRanges"
	const sourceRangesMessage = "spec.loadBalancerSourceRanges prevents opening listeners"
	if restricted && !leaving {
		r.warn(s, sourceRangesReason, sourceRangesMessage)
	}
	if portErr != nil && !leaving {
		r.warn(s, "InvalidPorts", portErr.Error())
	}
	b, err := r.loadBinding(s)
	if b != nil {
		scoped := *r
		scoped.Store = reservationIdentityStore{LBStore: r.Store, owner: r.serviceOwner(s), legacyVIPs: b.LegacyVIPs, cleanup: leaving}
		r = &scoped
	}
	if b == nil && (shutdown || leaving) && (err != nil || !leaving) {
		// A damaged checkpoint cannot authorize writes. Only current-target
		// reservations with the complete deployment and Service identity can.
		found, closeErr := r.disableUnboundReservations(ctx, s)
		err = errors.Join(err, closeErr)
		if found && err == nil {
			err = errors.New("Service reservation without a valid binding")
		}
	}
	if err != nil {
		r.warn(s, "InvalidBinding", err.Error())
		return ctrl.Result{}, errors.Join(errOwnership, err)
	}
	if b == nil {
		records := publicationRecords(s)
		for _, addr := range records {
			if !r.allowedAddress(addr) {
				return ctrl.Result{}, fmt.Errorf("%w: published VIP %s outside allowedVIPCIDRs", errOwnership, addr)
			}
		}
		if len(records) > 0 {
			if !leaving {
				return r.restoreUnboundPublications(ctx, s, records)
			}
			// Close any verified listener before withdrawing the last evidence.
			// The collector will delete remaining reservations for the exited Service.
			if _, err := r.disableUnboundReservations(ctx, s); err != nil {
				return ctrl.Result{}, errors.Join(errOwnership, err)
			}
			s.Status.LoadBalancer.Ingress = slices.DeleteFunc(s.Status.LoadBalancer.Ingress, func(entry corev1.LoadBalancerIngress) bool {
				addr := ingressAddr(entry)
				return addr.IsValid() && records[addressFamily(addr)] == addr
			})
		}
	}
	if leaving && b == nil {
		removed := meta.RemoveStatusCondition(&s.Status.Conditions, requestCondition)
		if meta.RemoveStatusCondition(&s.Status.Conditions, syncCondition) || removed {
			return ctrl.Result{}, r.Client.Status().Update(ctx, s)
		}
		return ctrl.Result{}, nil
	}
	if s.UID == "" {
		return ctrl.Result{}, errors.New("missing Service UID")
	}
	if leaving {
		return ctrl.Result{}, newReconcilePass(r, s, b).cleanupExit(ctx)
	}
	var recovered bool
	var lostPublications []netip.Addr
	frozen := make(map[corev1.IPFamily]bool)
	var recoveryErr error
	if b != nil {
		for _, f := range []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol} {
			// Recover into a copy so a failed family cannot checkpoint partial evidence.
			original := b.Families[f]
			if original != nil {
				copy := *original
				b.Families[f] = &copy
			}
			familyResult, familyErr := r.recoverPublishedFamily(ctx, s, b, f)
			if familyResult.lostPublication.IsValid() {
				lostPublications = append(lostPublications, familyResult.lostPublication)
			}
			if familyErr != nil {
				if original == nil {
					delete(b.Families, f)
				} else {
					b.Families[f] = original
				}
				frozen[f] = true
				err = errors.Join(err, familyErr)
			} else {
				recovered = recovered || familyResult.changed
			}
		}
	}
	run := newReconcilePass(r, s, b)
	for _, addr := range lostPublications {
		run.tracked[addr] = true
		run.forgetPublication(addressFamily(addr), addr)
	}
	requested, requestErr := RequestedVIPs(s, r.Allowed)
	if b != nil {
		// A shared snapshot may predate an open candidate whose status write
		// conflicted. Account for it before advancing a same-family switch.
		for f, want := range requested {
			if fb := b.Families[f]; fb != nil && fb.Current.IsValid() && fb.Current != want {
				b.InventoryPending = true
				break
			}
		}
	}
	if b != nil && !shutdown && !recovered && err == nil && !b.InventoryPending {
		observed, scanErr := r.Store.ObservedVIPs(ctx, b.UID)
		if scanErr != nil {
			r.warn(s, "InventoryScanFailed", scanErr.Error())
			for f, want := range requested {
				// A restored binding can omit an active, superseded candidate.
				// Obtain a fresh inventory before starting another switch.
				if fb := b.Families[f]; fb == nil || fb.Current != want {
					b.InventoryPending = true
				}
			}
			if requested != nil {
				for f := range b.Families {
					if !requested[f].IsValid() {
						b.InventoryPending = true
					}
				}
				for _, entry := range s.Status.LoadBalancer.Ingress {
					addr := ingressAddr(entry)
					if r.allowedAddress(addr) && !requested[addressFamily(addr)].IsValid() {
						b.InventoryPending = true
					}
				}
			}
			if !b.InventoryPending {
				run.inputReason, run.inputMessage = "OwnershipUnknown", scanErr.Error()
			}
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
		if inventoryErr == nil && err == nil {
			b.InventoryPending = len(run.unrecorded) != 0
		}
		if err != nil || inventoryErr != nil {
			advanceHealthy := false
			for _, f := range []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol} {
				if requested != nil && !requested[f].IsValid() {
					// Retirement needs no current/candidate choice. Preserve the
					// checkpoint until every family's recovery is conclusive.
					err = errors.Join(err, run.cleanupRemovedFamily(ctx, f, inventoryErr == nil))
					continue
				}
				if !frozen[f] && (requested[f].IsValid() || b.Families[f] != nil) {
					advanceHealthy = true
				}
			}
			if advanceHealthy && inventoryErr == nil && !shutdown {
				run.frozen = frozen
				recoveryErr = errors.Join(errOwnership, err)
				err = nil
			}
		}
		err = errors.Join(err, inventoryErr)
		var checkpointErr error
		checkpointPending := recovered && err != nil
		if recovered && !checkpointPending {
			_, checkpointErr = run.saveBinding(ctx)
			err = errors.Join(err, checkpointErr)
		}
		if (err != nil || recovered) && shutdown {
			err = errors.Join(err, run.disableForRecovery(ctx))
		} else if inventoryErr != nil {
			run.request = requested
			run.frozen = frozen
			for _, addr := range run.unrecorded {
				// An out-of-scope object can invalidate an otherwise readable
				// inventory. Keep verified in-scope extras reserved and closed.
				f := addressFamily(addr)
				if !frozen[f] && !confirmedPublication(s, addr) {
					err = errors.Join(err, run.disableAddress(ctx, f, addr))
				}
			}
			err = errors.Join(err, run.reconcileFamilies(ctx, true))
		}
		if checkpointErr == nil {
			err = errors.Join(err, run.withdrawLostPublications(ctx, checkpointPending, frozen))
		}
		if err != nil {
			r.warn(s, "BindingRecoveryFailed", err.Error())
			return ctrl.Result{}, errors.Join(errOwnership, err)
		}
		if recovered {
			return ctrl.Result{RequeueAfter: time.Millisecond}, recoveryErr
		}
	}
	run.request = requested
	if requestErr != nil {
		run.inputReason, run.inputMessage = "InvalidVIPRequest", requestErr.Error()
		r.warn(s, "InvalidVIPRequest", requestErr.Error())
	}
	if restricted {
		run.inputReason, run.inputMessage = sourceRangesReason, sourceRangesMessage
	}
	if portErr != nil {
		run.inputReason, run.inputMessage = "InvalidPorts", portErr.Error()
	}
	if b == nil && (run.request == nil || restricted || portErr != nil) {
		return run.finish(ctx, nil)
	}
	if b == nil {
		run.b = r.newBinding(s)
	}
	unrecordedErr := run.reconcileUnrecorded(ctx, shutdown)
	run.prepareFamilies(!shutdown)
	changed, err := run.saveBinding(ctx)
	if err != nil || changed {
		if shutdown {
			// Closing owned listeners does not depend on publishing the
			// candidate-to-current checkpoint or any Service metadata write.
			err = errors.Join(err, newReconcilePass(r, s, run.b).disable(ctx))
		}
		return ctrl.Result{RequeueAfter: time.Millisecond}, errors.Join(err, unrecordedErr, recoveryErr)
	}
	if restricted || portErr != nil {
		return run.finish(ctx, errors.Join(unrecordedErr, run.disable(ctx)))
	}
	return run.finish(ctx, errors.Join(recoveryErr, unrecordedErr, run.reconcileFamilies(ctx, false)))
}

type reconcilePass struct {
	*Reconciler
	s                         *corev1.Service
	b                         *binding
	request                   map[corev1.IPFamily]netip.Addr
	tracked                   map[netip.Addr]bool
	published                 map[corev1.IPFamily]netip.Addr
	acknowledged              map[corev1.IPFamily]netip.Addr
	unrecorded                []netip.Addr
	lostPublications          []netip.Addr
	inputReason, inputMessage string
	frozen                    map[corev1.IPFamily]bool
	blockCandidate            map[corev1.IPFamily]bool
}

func newReconcilePass(r *Reconciler, s *corev1.Service, b *binding) *reconcilePass {
	p := &reconcilePass{Reconciler: r, s: s, b: b, tracked: map[netip.Addr]bool{}, published: map[corev1.IPFamily]netip.Addr{}, acknowledged: map[corev1.IPFamily]netip.Addr{}}
	if b != nil {
		records := publicationRecords(s)
		for f, fb := range b.Families {
			if addr := records[f]; addr.IsValid() && (addr == fb.Current || addr == fb.Candidate) {
				p.acknowledged[f] = addr
			}
			for _, addr := range fb.addresses() {
				// A shared status writer can add Current again after its
				// publication was withdrawn. Reclaim that entry only after
				// a successful reconciliation of the Incus object.
				if addr == fb.Current && hasIngress(s, addr) && records[f] != addr {
					continue
				}
				if addr == fb.Candidate && fb.externalCandidate(s) || addr == fb.Retiring && fb.externalRetiring {
					continue
				}
				p.tracked[addr] = true
				if addr != fb.Retiring && hasIngress(s, addr) {
					p.published[f] = addr
				}
			}
		}
	}
	return p
}

func (p *reconcilePass) forgetPublication(f corev1.IPFamily, addr netip.Addr) {
	if p.published[f] == addr || confirmedPublication(p.s, addr) {
		p.lostPublications = append(p.lostPublications, addr)
	}
	if p.published[f] == addr {
		delete(p.published, f)
	}
	if p.acknowledged[f] == addr {
		delete(p.acknowledged, f)
	}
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
		// Once retired, a legacy address must meet the full identity check if
		// requested again. Preserve the store's snapshot for this pass.
		p.b.LegacyVIPs = slices.DeleteFunc(slices.Clone(p.b.LegacyVIPs), func(addr netip.Addr) bool {
			fb := p.b.Families[addressFamily(addr)]
			return fb == nil || !slices.Contains(fb.addresses(), addr)
		})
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
		return errors.Join(errRetirement, p.failure(f, addr, err), p.disableAddress(ctx, f, addr))
	}
	p.forgetPublication(f, addr)
	if p.vipReleased != nil {
		p.vipReleased(ctx, client.ObjectKeyFromObject(p.s), addr)
	}
	return nil
}

func (p *reconcilePass) removeFamily(ctx context.Context, f corev1.IPFamily, fb *familyBinding) error {
	var result error
	for _, addr := range fb.addresses() {
		if err := p.retire(ctx, f, addr); err != nil {
			result = errors.Join(result, err)
		}
	}
	if result == nil {
		delete(p.b.Families, f)
	}
	return result
}

func (p *reconcilePass) cleanupRemovedFamily(ctx context.Context, f corev1.IPFamily, retire bool) error {
	targets := make(map[netip.Addr]bool)
	if fb := p.b.Families[f]; fb != nil {
		for _, addr := range fb.addresses() {
			targets[addr] = true
		}
	}
	for _, addr := range p.unrecorded {
		if addressFamily(addr) == f {
			targets[addr] = true
		}
	}
	if published := publicationRecords(p.s)[f]; p.allowedAddress(published) {
		targets[published] = true
	}
	if !retire {
		// Status supplies point-lookup hints when inventory is unavailable.
		for _, entry := range p.s.Status.LoadBalancer.Ingress {
			if addr := ingressAddr(entry); addressFamily(addr) == f && p.allowedAddress(addr) {
				targets[addr] = true
			}
		}
	}
	var result error
	for addr := range targets {
		if retire {
			result = errors.Join(result, p.retire(ctx, f, addr))
		} else {
			result = errors.Join(result, p.disableAddress(ctx, f, addr))
		}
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
	// The shared ingress and the binding can both lag the publication record.
	// Point-check every in-scope hint even when the network inventory fails.
	targets := make(map[netip.Addr]bool)
	for _, addr := range p.unrecorded {
		targets[addr] = true
	}
	for _, addr := range publicationRecords(p.s) {
		targets[addr] = true
	}
	for _, entry := range p.s.Status.LoadBalancer.Ingress {
		targets[ingressAddr(entry)] = true
	}
	for addr := range targets {
		if !p.allowedAddress(addr) {
			continue
		}
		f := addressFamily(addr)
		if fb := p.b.Families[f]; fb != nil && slices.Contains(fb.addresses(), addr) {
			continue
		}
		result = errors.Join(result, p.disableAddress(ctx, f, addr))
	}
	return result
}

// Disable only verified, owned objects. An absent or foreign address already
// satisfies the shutdown request. Keep its binding for subsequent recovery.
func (p *reconcilePass) disableAddress(ctx context.Context, f corev1.IPFamily, addr netip.Addr) error {
	err := p.Store.Disable(ctx, p.b.UID, addr)
	if errors.Is(err, incus.ErrNotFound) || errors.Is(err, incus.ErrConflict) {
		p.forgetPublication(f, addr)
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
