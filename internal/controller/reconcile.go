package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/c1emon/incus-lb-controller/internal/config"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type LBStore interface {
	Reservations(context.Context, string) ([]incus.Reservation, error)
	OwnsReservation(context.Context, incus.Reservation) (bool, error)
	EnsureReservation(context.Context, incus.Reservation, incus.Rules) error
	UpdateReservation(context.Context, incus.Reservation, incus.Rules) error
	DisableReservation(context.Context, incus.Reservation) error
	DeleteReservation(context.Context, incus.Reservation) error
	OwnedVIPs(context.Context, string) ([]netip.Addr, error)
	ObservedReservations(context.Context, incus.ServiceOwner) ([]netip.Addr, error)
	Subnets(context.Context) (map[bool]netip.Prefix, error)
}

type Reconciler struct {
	watch                      cache.SharedIndexInformer
	earlyReleases              *sync.Map
	notify                     func(context.Context, []string, client.ObjectKey)
	claims                     claimSet
	incompleteView             bool
	stopHints                  func(netip.Addr) claimSet
	snapshots                  SnapshotStore
	disputed                   map[netip.Addr]bool
	pendingBindings            map[incus.Reservation]string // single worker, until the Service patch succeeds
	pendingClaims              map[types.UID]claimWrite
	Client                     client.Client
	Reader                     client.Reader
	Recorder                   events.EventRecorder
	Endpoint, Project, Network string
	WatchNamespaces            config.NamespaceScope
	DeploymentUID              string
	Allowed                    []netip.Prefix
	Selector                   map[string]string
	Store                      LBStore
	DriftInterval              time.Duration // Zero uses the one-minute drift check.
	metrics                    *controllerMetrics
	vipReleased                func(context.Context, client.ObjectKey, netip.Addr)
}

func (r *Reconciler) warn(s *corev1.Service, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Eventf(s, nil, corev1.EventTypeWarning, reason, "Reconcile", "%s", message)
	}
}

// A direct Service read and resourceVersion-guarded writes prevent an older
// request from publishing a candidate after an annotation or policy change.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r, viewErr := r.view(ctx)
	claimCtx := ctx
	var hint *claim
	if viewErr != nil {
		r.incompleteView = true
		// A hung Claim API must not monopolize the single worker.
		var cancel context.CancelFunc
		claimCtx, cancel = context.WithTimeout(ctx, time.Second)
		defer cancel()
		if r.claims == nil {
			r.stopHints = func(ip netip.Addr) claimSet {
				return r.readStopHints(claimCtx, ip, hint)
			}
		}
	}
	var c *claim
	if req.Namespace == "" && req.Name != "" {
		c = r.claims[req.Name]
		if viewErr != nil && r.claims == nil {
			// A failed LIST must not prevent withdrawing a stale receipt.
			// A single GET cannot establish a complete allocation view.
			var live claim
			if err := r.Reader.Get(claimCtx, req.NamespacedName, &live); err != nil {
				viewErr = errors.Join(viewErr, client.IgnoreNotFound(err))
			} else if live.UID != "" && live.Generation > 0 && r.scope(&live) {
				c = &live
				hint = c
			}
		}
		if c != nil {
			viewErr = errors.Join(viewErr, r.retryClaimCheckpoint(claimCtx, c))
		}
	}
	if req.Namespace == "" && viewErr != nil {
		// Inventory failure blocks allocation, but a scoped Claim read can
		// still revoke a stale success while the Kubernetes API is healthy.
		stopErr := r.shrink(ctx)
		if c != nil && sameRound(c) && (c.Status.Result == "Reserved" && c.Spec.Intent != "Release" ||
			c.Spec.Intent == "Release" && c.Status.Reason == releasing) {
			// The Incus scan may have consumed the entire read budget.
			writeCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			viewErr = r.unknown(writeCtx, c, viewErr)
		}
		return ctrl.Result{}, errors.Join(viewErr, stopErr)
	}
	if req.Namespace == "" && req.Name != "" {
		return r.reconcileClaim(ctx, req.NamespacedName)
	}
	// The empty key schedules collection even when no Services are present.
	if req == (ctrl.Request{}) {
		if err := r.collectReservations(ctx); err != nil && ctx.Err() == nil {
			ctrl.LoggerFrom(ctx).Error(err, "recover Service reservations")
		}
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}
	if req.Name == "" || !r.WatchNamespaces.Contains(req.Namespace) {
		return ctrl.Result{}, nil
	}
	s := new(corev1.Service)
	if err := r.Reader.Get(ctx, req.NamespacedName, s); err != nil {
		if apierrors.IsNotFound(err) {
			r.metrics.listenerIdentity(req.NamespacedName, "")
			r.metrics.pruneCleanupSlots(req.NamespacedName, "", nil)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	r.metrics.listenerIdentity(req.NamespacedName, s.UID)
	if viewErr != nil {
		in := r.classify(s)
		if in.leaving || in.shutdown() {
			r.metrics.replaceListeners(s, nil)
		} else {
			r.metrics.pruneListeners(s, nil)
		}
	}
	pruneErr := r.prune(ctx, s)
	for res, op := range r.pendingBindings {
		if res.Owner == r.serviceOwner(s) {
			err := r.checkpointBinding(ctx, res, op)
			return ctrl.Result{RequeueAfter: time.Millisecond}, errors.Join(err, viewErr, pruneErr)
		}
	}
	if viewErr != nil {
		return ctrl.Result{}, r.reportSyncError(ctx, s, errors.Join(viewErr, pruneErr))
	}
	result, err := r.reconcileService(ctx, s)
	err = errors.Join(err, pruneErr)
	if err != nil {
		err = r.reportSyncError(ctx, s, err)
	}
	return result, err
}

func (r *Reconciler) reconcileService(ctx context.Context, s *corev1.Service) (ctrl.Result, error) {
	input := r.classify(s)
	leaving, shutdown := input.leaving, input.shutdown()
	portErr, restriction := input.portErr, input.restriction
	restricted := restriction != ""
	const sourceRangesReason = "UnsupportedLoadBalancerSourceRanges"
	sourceRangesMessage := "Unsupported source restriction in " + restriction
	if restricted && !leaving {
		r.warn(s, sourceRangesReason, sourceRangesMessage)
	}
	if portErr != nil && !leaving {
		r.warn(s, "InvalidPorts", portErr.Error())
	}
	b, err := r.loadBinding(s)
	if err == nil {
		r.metrics.pruneCleanupSlots(client.ObjectKeyFromObject(s), string(s.UID), b)
	}
	requested, requestErr := input.request, input.requestErr
	if leaving || shutdown {
		r.metrics.replaceListeners(s, nil)
	} else if err == nil {
		r.metrics.pruneListeners(s, listenerFamilies(s, requested, b))
	}
	store := r.storeFor(s, b)
	var parkErr, listErr error
	var owned []netip.Addr
	parking := !shutdown && input.hasParkedFamily()
	if parking {
		owned, listErr = store.inventory(ctx)
		park := newReconcilePass(r, store, s, b)
		park.unrecorded = owned
		parkErr = park.parkRemoved(ctx, listErr)
		if apierrors.IsConflict(parkErr) {
			return ctrl.Result{}, parkErr
		}
		if parkErr != nil {
			parkErr = errors.Join(errOwnership, parkErr)
		}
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
		if len(records) == 0 && parkErr != nil {
			return ctrl.Result{}, parkErr
		}
		for _, addr := range records {
			if !r.allowedAddress(addr) {
				return ctrl.Result{}, fmt.Errorf("%w: published VIP %s outside allowedVIPCIDRs", errOwnership, addr)
			}
		}
		if len(records) > 0 {
			if !leaving {
				// A failed inventory for a parked family does not invalidate
				// direct ownership checks for a surviving publication.
				result, restoreErr := r.restoreUnboundPublications(ctx, s, records)
				if parkErr != nil {
					return ctrl.Result{}, errors.Join(parkErr, restoreErr)
				}
				return result, restoreErr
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
		r.metrics.observedCleanup(s)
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
	// Classify recorded slots before recovery starts verifying their ownership.
	store.observeBoundCleanup(s, b, leaving, requested)
	if leaving {
		run := newReconcilePass(r, store, s, b)
		return ctrl.Result{}, run.cleanupExit(ctx)
	}
	recovery := r.recoverBinding(ctx, store, s, b)
	if recovery.changed {
		store.observeBoundCleanup(s, b, false, requested)
	}
	run := newReconcilePass(r, store, s, b)
	run.serviceInput = input
	run.frozen = recovery.frozen
	run.maintainCurrent = recovery.maintainCurrent
	for _, addr := range recovery.lostPublications {
		run.tracked[addr] = true
		run.forgetPublication(addressFamily(addr), addr)
	}
	var recoveryErr error // Report the failed family after advancing a healthy sibling.
	// Parking already required a fresh inventory. Use it for the surviving
	// family too, even if the shared snapshot predates a candidate.
	if run.needsFreshInventory(ctx, requested, parking || shutdown || recovery.changed || recovery.err != nil) {
		if !parking {
			owned, listErr = store.inventory(ctx)
		}
		inventoryErr := run.discoverUnrecorded(owned, listErr)
		var blockingErr error
		if inventoryErr == nil && recovery.err == nil {
			b.InventoryPending = len(run.unrecorded) != 0
		} else {
			familyErr := recovery.err
			advanceHealthy := false
			for _, f := range []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol} {
				if input.action(f) == releaseFamily {
					// A removed family has no switch to reconstruct.
					familyErr = errors.Join(familyErr, run.cleanupRemovedFamily(ctx, f, inventoryErr == nil))
					continue
				}
				if recovery.maintainCurrent[f] || !recovery.frozen[f] && (requested[f].IsValid() || b.Families[f] != nil) {
					advanceHealthy = true
				}
			}
			if advanceHealthy && inventoryErr == nil && !shutdown {
				recoveryErr = errors.Join(errOwnership, familyErr)
			} else {
				blockingErr = errors.Join(familyErr, inventoryErr)
			}
		}
		var checkpointErr error
		checkpointPending := recovery.changed && blockingErr != nil
		if recovery.changed && !checkpointPending {
			_, checkpointErr = run.saveBinding(ctx)
			blockingErr = errors.Join(blockingErr, checkpointErr)
		}
		if (blockingErr != nil || recovery.changed) && shutdown {
			blockingErr = errors.Join(blockingErr, run.disableForRecovery(ctx))
			if input.hasParkedFamily() && checkpointErr == nil {
				blockingErr = errors.Join(blockingErr, run.withdrawParked(ctx))
			}
		} else if inventoryErr != nil {
			for _, addr := range run.unrecorded {
				// An out-of-scope object can invalidate an otherwise readable
				// inventory. Keep verified in-scope extras reserved and closed.
				f := addressFamily(addr)
				if input.action(f) != parkFamily && !recovery.frozen[f] && !confirmedPublication(s, addr) {
					blockingErr = errors.Join(blockingErr, run.disableAddress(ctx, f, addr))
				}
			}
			blockingErr = errors.Join(blockingErr, run.reconcileFamilies(ctx, true))
		}
		if checkpointErr == nil {
			blockingErr = errors.Join(blockingErr, run.withdrawLostPublications(ctx, checkpointPending, recovery.frozen))
		}
		if blockingErr != nil {
			r.warn(s, "BindingRecoveryFailed", blockingErr.Error())
			return ctrl.Result{}, errors.Join(errOwnership, blockingErr, parkErr)
		}
		if recovery.changed {
			return ctrl.Result{RequeueAfter: time.Millisecond}, errors.Join(parkErr, recoveryErr)
		}
	}
	if recovery.err == nil && run.inputReason != "OwnershipUnknown" {
		defer r.metrics.observedCleanup(s)
	}
	if requestErr != nil {
		run.inputReason, run.inputMessage = "InvalidVIPRequest", requestErr.Error()
		r.warn(s, "InvalidVIPRequest", requestErr.Error())
	}
	if restricted {
		run.inputReason, run.inputMessage = sourceRangesReason, sourceRangesMessage
	}
	if portErr != nil && !restricted {
		run.inputReason, run.inputMessage = "InvalidPorts", portErr.Error()
	}
	if b == nil && (run.request == nil || shutdown) {
		return run.finish(ctx, nil)
	}
	if b == nil {
		run.b = r.newBinding(s)
	}
	unrecordedErr := errors.Join(parkErr, run.reconcileUnrecorded(ctx, shutdown))
	run.prepareFamilies()
	changed, err := run.saveBinding(ctx)
	if err != nil || changed {
		if shutdown {
			// Closing owned listeners does not depend on publishing the
			// candidate-to-current checkpoint or any Service metadata write.
			err = errors.Join(err, newReconcilePass(r, store, s, run.b).disable(ctx))
		}
		return ctrl.Result{RequeueAfter: time.Millisecond}, errors.Join(err, unrecordedErr, recoveryErr)
	}
	if shutdown {
		return run.finish(ctx, errors.Join(unrecordedErr, run.disable(ctx)))
	}
	return run.finish(ctx, errors.Join(recoveryErr, unrecordedErr, run.reconcileFamilies(ctx, false)))
}

type reconcilePass struct {
	*Reconciler
	store serviceStore
	s     *corev1.Service
	b     *binding
	serviceInput
	tracked                   map[netip.Addr]bool
	published                 map[corev1.IPFamily]netip.Addr
	candidateRules            map[corev1.IPFamily]incus.Rules
	acknowledged              map[corev1.IPFamily]netip.Addr
	unrecorded                []netip.Addr
	lostPublications          []netip.Addr
	inputReason, inputMessage string
	frozen                    map[corev1.IPFamily]bool
	maintainCurrent           map[corev1.IPFamily]bool
	blockCandidate            map[corev1.IPFamily]bool
}

func newReconcilePass(r *Reconciler, store serviceStore, s *corev1.Service, b *binding) *reconcilePass {
	p := &reconcilePass{Reconciler: r, store: store, s: s, b: b, tracked: map[netip.Addr]bool{}, published: map[corev1.IPFamily]netip.Addr{}, acknowledged: map[corev1.IPFamily]netip.Addr{}}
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
		if len(p.b.UnresolvedWrites) != 0 {
			return false, incus.ErrUncertain
		}
		if _, bound := s.Annotations[bindingKey]; !bound && !slices.Contains(s.Finalizers, Finalizer) {
			return false, nil
		}
		delete(s.Annotations, bindingKey)
		s.Finalizers = slices.DeleteFunc(s.Finalizers, func(f string) bool { return f == Finalizer })
	} else {
		// Once retired, a legacy address must meet the full identity check if
		// requested again. Preserve the store's snapshot for this pass.
		p.b.LegacyVIPs = slices.DeleteFunc(slices.Clone(p.b.LegacyVIPs), func(addr netip.Addr) bool {
			fb := p.b.Families[addressFamily(addr)]
			return fb == nil || !slices.Contains(fb.addresses(), addr)
		})
		records, sources := readPublications(s)
		for f, fb := range p.b.Families {
			if !p.frozen[f] && fb.Current.IsValid() && records[f] == fb.Current {
				fb.CurrentVersion = sources[fb.Current].version
			}
		}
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
