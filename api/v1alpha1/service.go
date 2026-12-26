package v1alpha1

// Service class and per-family VIP sources.
const (
	LoadBalancerClass   = Group + "/ovn"
	VIP4Annotation      = Group + "/vip4"
	VIP6Annotation      = Group + "/vip6"
	VIP4ClaimAnnotation = VIP4Annotation + "-claim"
	VIP6ClaimAnnotation = VIP6Annotation + "-claim"
)

// Controller-managed Service metadata and status condition types.
const (
	BindingAnnotation           = Group + "/binding"
	ServiceFinalizer            = Group + "/cleanup"
	ConditionIPRequestSatisfied = Group + "/IPRequestSatisfied"
	ConditionReconciled         = Group + "/Reconciled"
)

// Reasons for ConditionIPRequestSatisfied.
const (
	ReasonRequestPending = "RequestPending"
	ReasonSatisfied      = "Satisfied"
)

// Additional reasons for ConditionReconciled, alongside ReasonVIPConflict
// and ReasonAwaitingPublication.
const (
	ReasonSucceeded                           = "Succeeded"
	ReasonInvalidVIPRequest                   = "InvalidVIPRequest"
	ReasonInvalidPorts                        = "InvalidPorts"
	ReasonUnsupportedLoadBalancerSourceRanges = "UnsupportedLoadBalancerSourceRanges"
	ReasonOwnershipUnknown                    = "OwnershipUnknown"
	ReasonCleanupPending                      = "CleanupPending"
	ReasonReconcileFailed                     = "ReconcileFailed"
)
