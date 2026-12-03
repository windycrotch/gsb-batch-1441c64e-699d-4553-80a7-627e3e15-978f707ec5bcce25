package models

import "testing"

func TestEvaluatePaymentStatusTransition(t *testing.T) {
	tests := []struct {
		name     string
		current  string
		incoming string
		want     PaymentStatusTransition
	}{
		{
			name:     "first callback on unset order is allowed",
			current:  "",
			incoming: "pending",
			want:     TransitionAllowed,
		},
		{
			name:     "pending to paid is allowed",
			current:  "pending",
			incoming: "paid",
			want:     TransitionAllowed,
		},
		{
			name:     "repeating the same status is a noop",
			current:  "paid",
			incoming: "paid",
			want:     TransitionNoop,
		},
		{
			name:     "repeating unset is a noop",
			current:  "",
			incoming: "",
			want:     TransitionNoop,
		},
		{
			name:     "late failed callback cannot overwrite paid order",
			current:  "paid",
			incoming: "failed",
			want:     TransitionRejected,
		},
		{
			name:     "late success callback cannot overwrite failed order",
			current:  "Failed",
			incoming: "Success",
			want:     TransitionRejected,
		},
		{
			name:     "refunded terminal order rejects every later status",
			current:  "refunded",
			incoming: "pending",
			want:     TransitionRejected,
		},
		{
			name:     "webhook Success value is treated as terminal",
			current:  "Success",
			incoming: "pending",
			want:     TransitionRejected,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := EvaluatePaymentStatusTransition(tt.current, tt.incoming); got != tt.want {
				t.Fatalf("EvaluatePaymentStatusTransition(%q, %q) = %v, want %v",
					tt.current, tt.incoming, got, tt.want)
			}
		})
	}
}

func TestIsTerminalPaymentStatus(t *testing.T) {
	terminal := []string{"paid", "Success", "failed", "Failed", "refunded"}
	for _, s := range terminal {
		if !IsTerminalPaymentStatus(s) {
			t.Errorf("expected %q to be terminal", s)
		}
	}
	nonTerminal := []string{"", "pending", "processing"}
	for _, s := range nonTerminal {
		if IsTerminalPaymentStatus(s) {
			t.Errorf("expected %q not to be terminal", s)
		}
	}
}
