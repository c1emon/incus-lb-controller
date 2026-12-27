package controller

import (
	"encoding/json"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	core "k8s.io/api/core/v1"
)

func TestOperationInventory(t *testing.T) {
	f, _ := claimFixture(t)
	f.steps(5)
	v := f.view()
	svc := f.get()
	owner := v.serviceOwner(svc)
	subject, e := v.subject(f.ctx, nil, owner, vipB)
	if e != nil {
		t.Fatal(e)
	}
	owner.UID = "previous"
	if _, err := v.subject(f.ctx, nil, owner, vipB); err == nil {
		t.Fatal("borrowed successor")
	}
	p := v.pendingFor(subject, vipB)
	p.Operation = &lbapi.Operation{ID: "one", Phase: "Dispatching"}
	subject.binding.PendingOperations = map[string]lbapi.Pending{p.VIP: p}
	raw, e := json.Marshal(subject.binding)
	if e != nil {
		t.Fatal(e)
	}
	svc.Annotations[lbapi.BindingAnnotation] = string(raw)
	svc.Finalizers = nil
	c := proposal("hold", nil)
	c.Finalizers = []string{v.marker()}
	p.Subject, p.UID = "Claim", string(c.UID)
	p.Operation = nil
	p.EmergencyStop = &lbapi.EmergencyStop{Batch: "two"}
	c.Status.PendingOperations = map[string]lbapi.Pending{p.VIP: p}
	entries, e := v.inventory(claimSet{c.Name: c}, []core.Service{*svc})
	if e != nil || len(entries[vipB]) != 2 || len(entries[vip6]) != 0 || len(entries[vipA]) != 0 {
		t.Fatal(entries, e)
	}
	p.Network = "other"
	c.Status.PendingOperations[p.VIP] = p
	if entries, e = v.inventory(claimSet{c.Name: c}, nil); e != nil || len(entries) != 0 {
		t.Fatal(entries, e)
	}
	p.Network = ""
	c.Status.PendingOperations[p.VIP] = p
	if _, e = v.inventory(claimSet{c.Name: c}, nil); e == nil {
		t.Fatal("unknown network")
	}
	f.r.Reader = unavailableServiceInventory{f.r.Reader}
	if _, e = f.r.view(f.ctx); e == nil {
		t.Fatal("partial Service list")
	}
}
