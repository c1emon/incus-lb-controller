package v1alpha1

// API identifiers for typed and dynamic Claim clients.
const (
	Group                       = "incus-lb.clemon.icu"
	Version                     = "v1alpha1"
	VIPReservationClaimKind     = "VIPReservationClaim"
	VIPReservationClaimResource = "vipreservationclaims"
)

// VIPReservationClaimSpec values. OnDelete is the CRD default.
const (
	ProtocolTCP = "TCP"
	ProtocolUDP = "UDP"

	ReleasePolicyOnDelete = "OnDelete"
	ReleasePolicyExplicit = "Explicit"

	IntentReserve = "Reserve"
	IntentRelease = "Release"
)

// VIPReservationClaimStatus.Result values. For explicit requests, match
// requestID and observedGeneration before acting on a receipt.
const (
	ResultPending     = "Pending"
	ResultReserved    = "Reserved"
	ResultRejected    = "Rejected"
	ResultUnknown     = "Unknown"
	ResultInvalidated = "Invalidated"
	ResultReleased    = "Released"
)

// Known Claim reasons. Consumers should tolerate new reasons. VIPConflict
// and AwaitingPublication can also appear on the Service.
const (
	ReasonOutsideDeployment        = "OutsideDeployment"
	ReasonCheckingRequest          = "CheckingRequest"
	ReasonAllocationMismatch       = "AllocationMismatch"
	ReasonVIPConflict              = "VIPConflict"
	ReasonAwaitingPublication      = "AwaitingPublication"
	ReasonProtected                = "Protected"
	ReasonWaitingForCurrentService = "WaitingForCurrentService"
	ReasonWaitingForPublication    = "WaitingForPublication"
	ReasonRechecking               = "Rechecking"
	ReasonRecovered                = "Recovered"
	ReasonPreviousVIPUnverified    = "PreviousVIPUnverified"
	ReasonVerificationFailed       = "VerificationFailed"
	ReasonWriteUnresolved          = "WriteUnresolved"
	ReasonProtectionInterrupted    = "ProtectionInterrupted"
	ReasonDeleting                 = "Deleting"
)

// Reserve history preserved when the current result is Unknown.
const (
	ReasonPreviouslyReserved    = "PreviouslyReserved"
	ReasonReserveUnverified     = "ReserveUnverified"
	ReasonReserveHistoryUnknown = "ReserveHistoryUnknown"
)

// Explicit release progress and verification.
const (
	ReasonReleaseInProgress     = "ReleaseInProgress"
	ReasonReleaseUnverified     = "ReleaseUnverified"
	ReasonReleaseHistoryUnknown = "ReleaseHistoryUnknown"
	ReasonReleaseComplete       = "ReleaseComplete"
)

// ClaimFinalizerPrefix is followed by the deployment namespace UID for
// OnDelete Claims. Explicit consumers supply their own finalizer.
const ClaimFinalizerPrefix = ServiceFinalizer + "-v1-"
