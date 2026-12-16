package dns

import "testing"

func TestNewCheckerAndDomainField(t *testing.T) {
    checker := NewChecker()
    if checker == nil {
        t.Fatalf("expected non-nil DNS checker")
    }

    res := checker.Check("example.com")
    if res.Domain == "" {
        t.Fatalf("expected Domain to be populated in CheckResult, got empty string")
    }
    if res.Healthy && (!res.HasMX || !res.HasSPF || !res.HasDMARC) {
        t.Fatalf("expected Healthy=true only when MX, SPF, and DMARC checks pass: %+v", res)
    }
}
