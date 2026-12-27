package v1alpha1_test

import (
	"encoding/json"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestClaimStatusJSON(t *testing.T) {
	c := lbapi.VIPReservationClaim{Spec: lbapi.VIPReservationClaimSpec{VIP: "192.0.2.1"}}
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if status, ok := fields["status"]; ok {
		t.Errorf("unexpected status on creation: %s", status)
	}
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&c)
	if err != nil {
		t.Fatal(err)
	}
	if status, ok := obj["status"]; ok {
		t.Errorf("unexpected unstructured status on creation: %v", status)
	}
	c.Status = lbapi.VIPReservationClaimStatus{
		ObservedGeneration: 1, Result: lbapi.ResultReserved, CurrentVIP: c.Spec.VIP,
		LastTransitionTime: metav1.Now().Rfc3339Copy(),
	}
	data, err = json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var got lbapi.VIPReservationClaim
	if err := json.Unmarshal(data, &got); err != nil || got.Status != c.Status {
		t.Fatalf("status round trip: %+v, %v", got.Status, err)
	}
}

func TestClaimDeepCopy(t *testing.T) {
	for _, items := range [][]lbapi.VIPReservationClaim{nil, {}} {
		list := &lbapi.VIPReservationClaimList{Items: items}
		if copied := list.DeepCopyObject().(*lbapi.VIPReservationClaimList); (copied.Items == nil) != (items == nil) {
			t.Errorf("items changed from %#v to %#v", items, copied.Items)
		}
	}
	var c *lbapi.VIPReservationClaim
	if c.DeepCopy() != nil || c.DeepCopyObject() != nil {
		t.Error("nil Claim returned a non-nil runtime.Object")
	}
	var list *lbapi.VIPReservationClaimList
	if list.DeepCopy() != nil || list.DeepCopyObject() != nil {
		t.Error("nil list returned a non-nil runtime.Object")
	}
}

func TestClaimDeepCopyIsolation(t *testing.T) {
	remaining := int64(1)
	list := &lbapi.VIPReservationClaimList{
		ListMeta: metav1.ListMeta{RemainingItemCount: &remaining},
		Items: []lbapi.VIPReservationClaim{{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"key": "original"}},
			Spec:       lbapi.VIPReservationClaimSpec{ServiceRef: &lbapi.ServiceReference{Name: "original"}},
		}},
	}
	copy := list.DeepCopy()
	*copy.RemainingItemCount = 0
	copy.Items[0].Labels["key"] = "changed"
	copy.Items[0].Spec.ServiceRef.Name = "changed"
	if remaining != 1 || list.Items[0].Labels["key"] != "original" || list.Items[0].Spec.ServiceRef.Name != "original" {
		t.Fatal("list copy shares mutable state with original")
	}
}
