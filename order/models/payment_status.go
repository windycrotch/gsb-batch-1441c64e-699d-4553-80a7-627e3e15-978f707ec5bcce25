package models

// PaymentState enumerates the payment lifecycle states an order can occupy.
type PaymentState string

const (
	// PaymentUnset is the zero value stored before any callback arrives.
	PaymentUnset PaymentState = ""
	// PaymentPending means a checkout has been started but no terminal result
	// has been reported yet; later updates are still allowed.
	PaymentPending PaymentState = "pending"
	// PaymentPaid is a terminal state: money has been captured.
	PaymentPaid PaymentState = "paid"
	// PaymentSuccess mirrors the "Success" value emitted by the payment
	// service webhook and is terminal.
	PaymentSuccess PaymentState = "Success"
	// PaymentFailed is a terminal state: the payment can no longer succeed.
	PaymentFailed PaymentState = "failed"
	// PaymentFailure mirrors the "Failed" webhook value and is terminal.
	PaymentFailure PaymentState = "Failed"
	// PaymentRefunded is terminal: a captured payment has been reversed.
	PaymentRefunded PaymentState = "refunded"
)

// terminalPaymentStates is the set from which no further transition is legal.
// Late or replayed callbacks carrying any other status must be ignored rather
// than overwrite an already settled order.
var terminalPaymentStates = map[PaymentState]struct{}{
	PaymentPaid:     {},
	PaymentSuccess:  {},
	PaymentFailed:   {},
	PaymentFailure:  {},
	PaymentRefunded: {},
}

// IsTerminalPaymentStatus reports whether an order in the given status has
// already reached a state that must never be overwritten.
func IsTerminalPaymentStatus(status string) bool {
	_, ok := terminalPaymentStates[PaymentState(status)]
	return ok
}

// PaymentStatusTransition describes the result of evaluating a status update
// against the status currently stored on the order.
type PaymentStatusTransition int

const (
	// TransitionAllowed means the new status differs from the current one and
	// the order is not in a terminal state, so the write may proceed.
	TransitionAllowed PaymentStatusTransition = iota
	// TransitionNoop means exactly the same status was reported again. It is a
	// success and must not produce any additional side effects.
	TransitionNoop
	// TransitionRejected means a terminal order would have been overwritten by
	// a late or replayed callback; the stored status must stay untouched.
	TransitionRejected
)

// EvaluatePaymentStatusTransition encodes the order payment state machine:
//
//   - repeating the same status is an idempotent no-op (success, no writes);
//   - once an order is terminal, any different status is rejected;
//   - otherwise the transition is allowed.
func EvaluatePaymentStatusTransition(current, incoming string) PaymentStatusTransition {
	if incoming == current {
		return TransitionNoop
	}
	if IsTerminalPaymentStatus(current) {
		return TransitionRejected
	}
	return TransitionAllowed
}
