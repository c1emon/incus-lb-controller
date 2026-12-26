package controller

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// This condition is persisted in the same status update as ingress.
// Its status, reason, header and canonical per-family lines form a single
// compatibility contract. Reject the entire message on any malformed line.
const (
	requestCondition         = "incus-lb.clemon.icu/IPRequestSatisfied"
	pendingMessage           = "Requested VIPs are not all published"
	satisfiedMessage         = "All requested VIPs are published"
	pendingReason            = "RequestPending"
	satisfiedReason          = "Satisfied"
	claimSourceSeparator     = " via Claim UID "
	claimGenerationSeparator = " at Claim generation "
	versionSeparator         = " at Service version "
)

type publicationSource struct {
	uid, version string
	generation   int64
}

func publicationLine(addr netip.Addr) string {
	return fmt.Sprintf("Published %s VIP: %s", addressFamily(addr), addr)
}

// Only an exact per-family record from this controller's condition acknowledges
// a candidate. Legacy status has no record and is reconciled against Incus again.
func confirmedPublication(s *corev1.Service, addr netip.Addr) bool {
	return addr.IsValid() && publicationRecords(s)[addressFamily(addr)] == addr
}

func publicationRecords(s *corev1.Service) map[corev1.IPFamily]netip.Addr {
	records, _ := readPublications(s)
	return records
}

// Bind the Claim UID to the status commit itself. The binding annotation
// may be restored from an earlier checkpoint independently of status.
func readPublications(s *corev1.Service) (map[corev1.IPFamily]netip.Addr, map[netip.Addr]publicationSource) {
	condition := meta.FindStatusCondition(s.Status.Conditions, requestCondition)
	if condition == nil {
		return nil, nil
	}
	header, records, found := strings.Cut(condition.Message, "\n")
	if !found || !((condition.Status == metav1.ConditionTrue && condition.Reason == satisfiedReason && header == satisfiedMessage) ||
		(condition.Status == metav1.ConditionFalse && condition.Reason == pendingReason && header == pendingMessage)) {
		return nil, nil
	}
	result := make(map[corev1.IPFamily]netip.Addr)
	sources := make(map[netip.Addr]publicationSource)
	for line := range strings.SplitSeq(records, "\n") {
		line, version, versioned := strings.Cut(line, versionSeparator)
		if versioned && (version == "" || strings.ContainsAny(version, " \r\t")) {
			return nil, nil
		}
		line, rawGeneration, hasGeneration := strings.Cut(line, claimGenerationSeparator)
		line, uid, viaClaim := strings.Cut(line, claimSourceSeparator)
		if viaClaim && (uid == "" || strings.ContainsAny(uid, " \r\t")) {
			return nil, nil
		}
		var generation int64
		if hasGeneration {
			n, e := strconv.ParseInt(rawGeneration, 10, 64)
			if !viaClaim || !versioned || e != nil || n <= 0 || strconv.FormatInt(n, 10) != rawGeneration {
				return nil, nil
			}
			generation = n
		}
		_, raw, ok := strings.Cut(line, ": ")
		ip, err := netip.ParseAddr(raw)
		if !ok || err != nil || ip.Is4In6() || ip.Zone() != "" || line != publicationLine(ip) {
			return nil, nil
		}
		family := addressFamily(ip)
		if result[family].IsValid() {
			return nil, nil
		}
		result[family] = ip
		sources[ip] = publicationSource{uid: uid, version: version, generation: generation}
	}
	return result, sources
}

func publicationOrder(s *corev1.Service) []corev1.IPFamily {
	order := slices.Clone(s.Spec.IPFamilies)
	for _, f := range []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol} {
		if !slices.Contains(order, f) {
			order = append(order, f)
		}
	}
	return order
}

func setRequestCondition(s *corev1.Service, order []corev1.IPFamily, records map[corev1.IPFamily]netip.Addr, ok bool) {
	_, sources := readPublications(s)
	writePublications(s, order, records, sources, ok)
}

func writePublications(s *corev1.Service, order []corev1.IPFamily, records map[corev1.IPFamily]netip.Addr, sources map[netip.Addr]publicationSource, ok bool) {
	condition := metav1.Condition{Type: requestCondition, ObservedGeneration: s.Generation, Status: metav1.ConditionFalse, Reason: pendingReason, Message: pendingMessage}
	if ok {
		condition.Status = metav1.ConditionTrue
		condition.Reason = satisfiedReason
		condition.Message = satisfiedMessage
	}
	for _, f := range order {
		if addr := records[f]; addr.IsValid() {
			condition.Message += "\n" + publicationLine(addr)
			if uid := sources[addr].uid; uid != "" {
				condition.Message += claimSourceSeparator + uid
				if generation := sources[addr].generation; generation > 0 {
					condition.Message += claimGenerationSeparator + strconv.FormatInt(generation, 10)
				}
			}
			if version := sources[addr].version; version != "" {
				condition.Message += versionSeparator + version
			}
		}
	}
	meta.SetStatusCondition(&s.Status.Conditions, condition)
}
