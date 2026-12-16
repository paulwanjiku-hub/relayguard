package health

import (
	"math"
	"testing"
)

func TestBounceThresholdAndQuarantine(t *testing.T) {
	tr := NewTracker(DefaultBounceThreshold) // 2.0%

	// 49 delivered + 1 bounced = 1/50 = 2.0% -> NOT above 2.0%, must not quarantine.
	for i := 0; i < 49; i++ {
		if _, err := tr.Record(DeliveryEvent{
			Domain:    "mg.example.com",
			Recipient: "ok@example.com",
			EventType: "delivered",
		}); err != nil {
			t.Fatalf("unexpected delivery error: %v", err)
		}
	}

	state, err := tr.Record(DeliveryEvent{
		Domain:    "mg.example.com",
		Recipient: "bounce1@example.com",
		EventType: "bounced",
		Reason:    "550 mailbox unavailable",
	})
	if err != nil {
		t.Fatalf("unexpected bounce error: %v", err)
	}
	if math.Abs(state.BounceRatePct-2.0) > 1e-9 {
		t.Fatalf("expected 2.0%% bounce rate, got %.4f%%", state.BounceRatePct)
	}
	if state.Quarantined {
		t.Fatal("expected domain at exactly 2.0% bounce rate not to be quarantined")
	}

	// 1 more bounce out of 51 total = ~1.96%? Wait: 2/51 = 3.92% -> quarantined.
	// To cross strictly above 2.0% cleanly, test 1 bounced out of 10 delivered (1/11 = ~9.09%).
	tr2 := NewTracker(DefaultBounceThreshold)
	for i := 0; i < 10; i++ {
		_, _ = tr2.Record(DeliveryEvent{
			Domain:    "bulk.example.org",
			Recipient: "good@example.org",
			EventType: "delivered",
		})
	}
	over, err := tr2.Record(DeliveryEvent{
		Domain:    "bulk.example.org",
		Recipient: "bad@example.org",
		EventType: "bounced",
		Reason:    "550 user unknown",
	})
	if err != nil {
		t.Fatalf("unexpected bounce error: %v", err)
	}
	if !over.Quarantined {
		t.Fatalf("expected domain with %.2f%% bounce rate to be quarantined", over.BounceRatePct)
	}

	quarantined, rate := tr2.IsQuarantined("BULK.EXAMPLE.ORG")
	if !quarantined || rate <= 2.0 {
		t.Fatalf("expected IsQuarantined=true and rate>2.0, got quarantined=%v rate=%.2f", quarantined, rate)
	}
}

func TestTrackerInputValidation(t *testing.T) {
	tr := NewTracker(DefaultBounceThreshold)

	if _, err := tr.Record(DeliveryEvent{Domain: "", EventType: "bounced"}); err == nil {
		t.Fatal("expected error when domain is missing")
	}
	if _, err := tr.Record(DeliveryEvent{Domain: "example.com", EventType: "opened"}); err == nil {
		t.Fatal("expected error for unsupported event_type")
	}
}
