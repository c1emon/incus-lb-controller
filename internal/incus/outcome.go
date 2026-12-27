package incus

import "errors"

// Outcome describes the mutation RPC, independently of subsequent reads.
type Outcome string

const (
	Unsent        Outcome = "Unsent"
	Rejected      Outcome = "Rejected"
	Succeeded     Outcome = "Succeeded"
	Indeterminate Outcome = "Indeterminate"
)

type CommitError struct {
	Outcome Outcome
	Err     error
}

func (e *CommitError) Error() string { return e.Err.Error() }
func (e *CommitError) Unwrap() error { return e.Err }
func MutationOutcome(err error) Outcome {
	if err == nil {
		return Succeeded
	}
	var failure *CommitError
	if errors.As(err, &failure) {
		return failure.Outcome
	}
	return Indeterminate
}
