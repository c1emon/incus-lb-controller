package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
)

type reconcilePass struct {
	*reconcileView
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

func newReconcilePass(r *reconcileView, store serviceStore, s *corev1.Service, b *binding) *reconcilePass {
	p := &reconcilePass{reconcileView: r, store: store, s: s, b: b, tracked: map[netip.Addr]bool{}, published: map[corev1.IPFamily]netip.Addr{}, acknowledged: map[corev1.IPFamily]netip.Addr{}}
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
		if len(p.b.PendingOperations) != 0 {
			return false, incus.ErrUncertain
		}
		if _, bound := s.Annotations[lbapi.BindingAnnotation]; !bound && !slices.Contains(s.Finalizers, lbapi.ServiceFinalizer) {
			return false, nil
		}
		delete(s.Annotations, lbapi.BindingAnnotation)
		s.Finalizers = slices.DeleteFunc(s.Finalizers, func(f string) bool { return f == lbapi.ServiceFinalizer })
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
		if s.Annotations[lbapi.BindingAnnotation] == string(blob) {
			return false, nil
		}
		if s.Annotations == nil {
			s.Annotations = map[string]string{}
		}
		s.Annotations[lbapi.BindingAnnotation] = string(blob)
		if !slices.Contains(s.Finalizers, lbapi.ServiceFinalizer) {
			s.Finalizers = append(s.Finalizers, lbapi.ServiceFinalizer)
		}
	}
	return true, p.Client.Update(ctx, s)
}

func (p *reconcilePass) failure(f corev1.IPFamily, addr netip.Addr, err error) error {
	reason := "IncusOperationFailed"
	if errors.Is(err, incus.ErrConflict) {
		reason = lbapi.ReasonVIPConflict
	}
	failure := fmt.Errorf("%s VIP %s: %w", f, addr, err)
	p.warn(p.s, reason, failure.Error())
	return failure
}
