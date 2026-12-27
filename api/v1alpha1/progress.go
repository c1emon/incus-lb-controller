package v1alpha1

import (
	"maps"
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const ProtectionVersion = "v1"
const UnstartedAnnotation = "incus-lb.clemon.icu/unstarted"

type Protection struct {
	Version       string  `json:"version"`
	DeploymentUID string  `json:"deploymentUID"`
	ClaimUID      string  `json:"claimUID"`
	RequestID     string  `json:"requestID,omitempty"`
	Generation    int64   `json:"generation"`
	History       string  `json:"history"`
	VIP           string  `json:"vip"`
	Effective     int64   `json:"effective,omitempty"`
	Previous      *Marker `json:"previous,omitempty"`
}
type Marker struct {
	UID        string `json:"uid"`
	Generation int64  `json:"generation"`
	RequestID  string `json:"requestID,omitempty"`
}
type ReleaseProgress struct {
	RequestID  string  `json:"requestID"`
	Generation int64   `json:"generation"`
	Checkpoint int64   `json:"checkpoint"`
	Phase      string  `json:"phase"`
	Original   *Marker `json:"original,omitempty"`
}
type Pending struct {
	Subject       string         `json:"subject"`
	UID           string         `json:"uid"`
	DeploymentUID string         `json:"deploymentUID"`
	Endpoint      string         `json:"endpoint"`
	Project       string         `json:"project"`
	Network       string         `json:"network"`
	VIP           string         `json:"vip"`
	Family        string         `json:"family"`
	Operation     *Operation     `json:"operation,omitempty"`
	EmergencyStop *EmergencyStop `json:"emergencyStop,omitempty"`
}
type Operation struct {
	ID            string   `json:"id"`
	Phase         string   `json:"phase"`
	Outcome       string   `json:"outcome,omitempty"`
	Action        string   `json:"action"`
	Method        string   `json:"method"`
	Generation    int64    `json:"generation,omitempty"`
	RequestID     string   `json:"requestID,omitempty"`
	SourceVersion string   `json:"sourceVersion"`
	OriginalOwner string   `json:"originalOwner,omitempty"`
	TargetOwner   string   `json:"targetOwner,omitempty"`
	Marks         []Marker `json:"marks,omitempty"`
	Listeners     []string `json:"listeners,omitempty"`
	Postcondition string   `json:"postcondition"`
}
type EmergencyStop struct {
	Batch    string      `json:"batch"`
	Revision string      `json:"revision"`
	First    metav1.Time `json:"first"`
	Last     metav1.Time `json:"last"`
	Prior    bool        `json:"prior"`
}

func copyValue[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func (s VIPReservationClaimStatus) DeepCopy() VIPReservationClaimStatus {
	if s.Protection != nil {
		s.Protection = copyValue(s.Protection)
		s.Protection.Previous = copyValue(s.Protection.Previous)
	}
	if s.Release != nil {
		s.Release = copyValue(s.Release)
		s.Release.Original = copyValue(s.Release.Original)
	}
	s.PendingOperations = maps.Clone(s.PendingOperations)
	for ip, p := range s.PendingOperations {
		p.EmergencyStop = copyValue(p.EmergencyStop)
		if p.Operation != nil {
			p.Operation = copyValue(p.Operation)
			p.Operation.Marks = slices.Clone(p.Operation.Marks)
			p.Operation.Listeners = slices.Clone(p.Operation.Listeners)
		}
		s.PendingOperations[ip] = p
	}
	return s
}

func (s VIPReservationClaimStatus) Equal(t VIPReservationClaimStatus) bool {
	return equality.Semantic.DeepEqual(s, t)
}
