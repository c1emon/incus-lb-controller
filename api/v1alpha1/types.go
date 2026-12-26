// Package v1alpha1 defines the cluster-scoped VIP reservation API.
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

const Group = "incus-lb.clemon.icu"

var GroupVersion = schema.GroupVersion{Group: Group, Version: "v1alpha1"}

func AddToScheme(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &VIPReservationClaim{}, &VIPReservationClaimList{})
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}

type ServiceReference struct {
	Namespace string    `json:"namespace"`
	Name      string    `json:"name"`
	UID       types.UID `json:"uid,omitempty"`
}
type VIPReservationClaimSpec struct {
	VIP               string            `json:"vip"`
	LoadBalancerClass string            `json:"loadBalancerClass,omitempty"`
	Requester         string            `json:"requester,omitempty"`
	Protocol          string            `json:"protocol,omitempty"`
	ServicePort       int32             `json:"servicePort,omitempty"`
	ServiceRef        *ServiceReference `json:"serviceRef,omitempty"`
	RequireAllocated  bool              `json:"requireAllocated"`
	ReleasePolicy     string            `json:"releasePolicy,omitempty"`
	Intent            string            `json:"intent,omitempty"`
	RequestID         string            `json:"requestID,omitempty"`
}
type VIPReservationClaimStatus struct {
	ObservedGeneration   int64       `json:"observedGeneration"`
	RequestID            string      `json:"requestID,omitempty"`
	Result               string      `json:"result"`
	Reason               string      `json:"reason"`
	Message              string      `json:"message"`
	LastTransitionTime   metav1.Time `json:"lastTransitionTime"`
	CurrentVIP           string      `json:"currentVIP,omitempty"`
	CurrentVIPGeneration int64       `json:"currentVIPGeneration,omitempty"`
	CandidateVIP         string      `json:"candidateVIP,omitempty"`
	RetiringVIP          string      `json:"retiringVIP,omitempty"`
}
type VIPReservationClaim struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              VIPReservationClaimSpec   `json:"spec"`
	Status            VIPReservationClaimStatus `json:"status,omitempty"`
}
type VIPReservationClaimList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VIPReservationClaim `json:"items"`
}

func (c *VIPReservationClaim) DeepCopy() *VIPReservationClaim {
	if c == nil {
		return nil
	}
	out := *c
	c.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	if c.Spec.ServiceRef != nil {
		ref := *c.Spec.ServiceRef
		out.Spec.ServiceRef = &ref
	}
	return &out
}
func (c *VIPReservationClaim) DeepCopyObject() runtime.Object { return c.DeepCopy() }
func (l *VIPReservationClaimList) DeepCopyObject() runtime.Object {
	out := *l
	l.ListMeta.DeepCopyInto(&out.ListMeta)
	out.Items = make([]VIPReservationClaim, len(l.Items))
	for i := range l.Items {
		out.Items[i] = *l.Items[i].DeepCopy()
	}
	return &out
}
