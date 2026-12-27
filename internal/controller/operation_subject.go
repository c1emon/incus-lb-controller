package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Exactly one object holds the record. Never fall back to another UID.
type operationSubject struct {
	claim   *claim
	service *core.Service
	binding *binding
}

func (s operationSubject) object() client.Object {
	if s.claim != nil {
		return s.claim
	}
	return s.service
}
func (s operationSubject) records() map[string]lbapi.Pending {
	if s.claim != nil {
		return s.claim.Status.PendingOperations
	}
	return s.binding.PendingOperations
}

func (r *reconcileView) subject(ctx context.Context, c *claim, o incus.ServiceOwner, ip netip.Addr) (operationSubject, error) {
	var empty operationSubject
	if !r.allowedAddress(ip) {
		return empty, incus.ErrConflict
	}
	if c != nil {
		if err := r.fresh(ctx, c); err != nil {
			return empty, err
		}
		return r.claimSubject(c, ip)
	}
	return r.serviceSubject(ctx, o, ip, false)
}

func (r *reconcileView) serviceSubject(ctx context.Context, o incus.ServiceOwner, ip netip.Addr, stop bool) (operationSubject, error) {
	var empty operationSubject
	if !r.allowedAddress(ip) || o.UID == "" || o.DeploymentUID != r.DeploymentUID || !r.WatchNamespaces.Contains(o.Namespace) {
		return empty, errors.New("missing original Service identity")
	}
	svc := new(core.Service)
	var err error
	if stop {
		svc, err = r.stopOwner(ctx, o)
	} else {
		err = r.Reader.Get(ctx, client.ObjectKey{Namespace: o.Namespace, Name: o.Name}, svc)
	}
	if err != nil {
		return empty, err
	}
	if svc == nil || r.serviceOwner(svc) != o {
		return empty, incus.ErrConflict
	}
	b, e := r.loadBinding(svc)
	if e != nil || b == nil {
		return empty, errors.Join(e, errors.New("original Service lacks protected Binding"))
	}
	return operationSubject{service: svc, binding: b}, nil
}

func (r *reconcileView) claimSubject(c *claim, ip netip.Addr) (operationSubject, error) {
	var empty operationSubject
	if c.UID == "" || !r.allowedAddress(ip) || !r.scope(c) || len(c.Finalizers) == 0 || !r.protectionAddress(c, ip) {
		return empty, incus.ErrConflict
	}
	if _, ok := c.Annotations[lbapi.UnstartedAnnotation]; ok || c.Spec.ReleasePolicy == lbapi.ReleasePolicyExplicit && !r.identified(c) {
		return empty, errors.New("unverified Claim progress")
	}

	return operationSubject{claim: c.DeepCopy()}, nil
}

func (r *Reconciler) pendingFor(s operationSubject, ip netip.Addr) lbapi.Pending {
	kind := "Service"
	if s.claim != nil {
		kind = "Claim"
	}
	return lbapi.Pending{Subject: kind, UID: string(s.object().GetUID()), DeploymentUID: r.DeploymentUID, Endpoint: strings.TrimSuffix(r.Endpoint, "/"), Project: r.Project, Network: r.Network, VIP: ip.String(), Family: string(addressFamily(ip))}
}

type heldOperation struct {
	object client.Object
	record lbapi.Pending
}
type operationSet map[netip.Addr][]heldOperation

// The same gate supplies fresh facts for dispatch and positive checkpoints.
// Partial reads can increase risk even when the decision must be refused.
func (r *reconcileView) currentInventory(ctx context.Context, own terminalKey) (claimSet, []core.Service, operationSet, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	if r.CheckAdmission != nil {
		if err := r.CheckAdmission(ctx); err != nil {
			return nil, nil, nil, err
		}
	}
	cs, claimErr := r.listClaims(ctx)
	services, serviceErr := r.serviceInventory(ctx)
	set, dataErr := r.observeOperations(cs, services, own)
	return cs, services, set, errors.Join(claimErr, serviceErr, dataErr)
}

// Preserve conflicts as negative evidence even if finalizers or slots were
// lost. An unknown address cannot safely be localized to one family.
func (r *Reconciler) inventory(cs claimSet, services []core.Service) (operationSet, error) {
	result := operationSet{}
	collect := func(obj client.Object, entries map[string]lbapi.Pending) error {
		for raw, p := range entries {
			ip := address(raw)
			if !ip.IsValid() || raw != ip.String() || ip.Is4In6() || ip.Zone() != "" || p.VIP != raw || p.Project == "" || p.Network == "" || p.Endpoint == "" {
				return errors.New("pending operation has unknown network or VIP")
			}
			if strings.TrimSuffix(p.Endpoint, "/") != strings.TrimSuffix(r.Endpoint, "/") || p.Project != r.Project || p.Network != r.Network {
				continue
			}
			result[ip] = append(result[ip], heldOperation{obj, p})
		}
		return nil
	}
	for _, c := range cs {
		if err := collect(c, c.Status.PendingOperations); err != nil {
			return result, err
		}
	}
	for i := range services {
		s := &services[i]
		raw, ok := s.Annotations[lbapi.BindingAnnotation]
		if !ok {
			continue
		}
		var b binding
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.DisallowUnknownFields()
		if !json.Valid([]byte(raw)) || decoder.Decode(&b) != nil {
			return result, fmt.Errorf("unrecognized Service binding on %s/%s", s.Namespace, s.Name)
		}
		if b.Version != lbapi.ProtectionVersion {
			// A readable address is negative evidence only. Never adopt
			// slots or recovery authority from an unsupported version.
			if len(b.Families) == 0 || b.Endpoint == "" || b.Network == "" || b.Project == "" {
				return result, errors.New("cannot localize unsupported binding")
			}
			for _, family := range b.Families {
				if family == nil || len(family.addresses()) == 0 {
					return result, errors.New("cannot localize unsupported family")
				}
				for _, ip := range family.addresses() {
					if ip.Zone() != "" || ip.Is4In6() {
						return result, errors.New("invalid binding address")
					}
					if b.Network == r.Network && b.Project == r.Project && strings.TrimSuffix(b.Endpoint, "/") == strings.TrimSuffix(r.Endpoint, "/") {
						result[ip] = append(result[ip], heldOperation{object: s})
					}
				}
			}
		}
		if err := collect(s, b.PendingOperations); err != nil {
			return result, err
		}
	}
	return result, nil
}
