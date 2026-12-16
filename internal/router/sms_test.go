package router

import "testing"

func clearATEnv(t *testing.T) {
	t.Helper()
	t.Setenv("AT_USERNAME", "")
	t.Setenv("AT_API_KEY", "")
	t.Setenv("AT_SENDER_ID", "")
}

func TestSendE164Validation(t *testing.T) {
	clearATEnv(t)
	r := NewSMSRouter()

	validCases := []string{
		"+254712345678",
		"+12025550148",
		"+4915123456789",
	}
	for _, num := range validCases {
		resp, err := r.Send(SMSRequest{To: num, Message: "Hello"})
		if err != nil {
			t.Fatalf("expected valid E.164 %q to succeed, got error: %v", num, err)
		}
		if resp.Status != "sent" {
			t.Fatalf("expected status 'sent' for %q, got %q", num, resp.Status)
		}
	}

	invalidCases := []string{
		"0712345678",
		"254712345678",
		"+0123456789",
		"+12345",
		"+2547123456789012",
		"",
	}
	for _, num := range invalidCases {
		if _, err := r.Send(SMSRequest{To: num, Message: "Hello"}); err == nil {
			t.Fatalf("expected invalid E.164 %q to return an error", num)
		}
	}

	if _, err := r.Send(SMSRequest{To: "+254712345678", Message: "   "}); err == nil {
		t.Fatal("expected blank message body to return an error")
	}
}

func TestStopOptOutSuppressesOutboundSMS(t *testing.T) {
	clearATEnv(t)
	r := NewSMSRouter()
	target := "+254799999999"

	first, err := r.Send(SMSRequest{To: target, Message: "Alert 1"})
	if err != nil {
		t.Fatalf("unexpected error before opt-out: %v", err)
	}
	if first.Status != "sent" {
		t.Fatalf("expected initial send status 'sent', got %q", first.Status)
	}

	r.OptOut(target)

	if !r.IsSuppressed(target) {
		t.Fatalf("expected %q to be marked suppressed", target)
	}

	blocked, err := r.Send(SMSRequest{To: target, Message: "Alert 2"})
	if err != nil {
		t.Fatalf("unexpected error for suppressed recipient: %v", err)
	}
	if blocked.Status != "blocked" {
		t.Fatalf("expected status 'blocked', got %q", blocked.Status)
	}
	if blocked.Provider != "suppression_store" {
		t.Fatalf("expected provider 'suppression_store', got %q", blocked.Provider)
	}
}

func TestPrimaryOutageFailover(t *testing.T) {
	clearATEnv(t)
	r := NewSMSRouter()
	r.SetPrimaryDown(true)

	resp, err := r.Send(SMSRequest{To: "+254711111111", Message: "Failover test"})
	if err != nil {
		t.Fatalf("unexpected error during failover: %v", err)
	}
	if resp.Status != "sent_failover" {
		t.Fatalf("expected status 'sent_failover', got %q", resp.Status)
	}
	if resp.Provider != "backup_twilio_sandbox" {
		t.Fatalf("expected backup provider, got %q", resp.Provider)
	}
}
