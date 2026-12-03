package billing

import "errors"

var (
	ErrNoActiveSubscription = errors.New("no active subscription")
	ErrAlreadySubscribed    = errors.New("already subscribed")
	ErrSamePlan             = errors.New("already on the requested plan and interval")
	ErrInvalidPlan          = errors.New("invalid plan or interval")
	ErrNoPendingChange      = errors.New("no pending plan change")
)
