package main

import (
    "path/filepath"
    "testing"

    "relayguard/internal/audit"
    "relayguard/internal/health"
    "relayguard/internal/router"
    "relayguard/internal/store"
)

func TestSaveAndLoadStateRoundTrip(t *testing.T) {
    statePath := filepath.Join(t.TempDir(), "relayguard_state.json")
    persistence := store.NewFilePersistence(statePath)

    srcRouter := router.NewSMSRouter()
    srcTracker := health.NewTracker(health.DefaultBounceThreshold)
    srcAudit := audit.NewStore(50)

    srcRouter.OptOut("+254700111222")
    if _, err := srcTracker.Record(health.DeliveryEvent{
        Domain:    "bounced.example.co.ke",
        Recipient: "user@bounced.example.co.ke",
        EventType: "bounced",
        Reason:    "550 user unknown",
    }); err != nil {
        t.Fatalf("failed to record bounce event: %v", err)
    }
    srcAudit.RecordEvent("opt_out", "+254700111222", "suppressed", "Received STOP")
    srcAudit.RecordCRMSync("+254700111222", "opted_out", "hubspot_contacts_mock")

    saveState(persistence, srcRouter, srcTracker, srcAudit)

    dstRouter := router.NewSMSRouter()
    dstTracker := health.NewTracker(health.DefaultBounceThreshold)
    dstAudit := audit.NewStore(50)

    loadState(persistence, dstRouter, dstTracker, dstAudit)

    if !dstRouter.IsSuppressed("+254700111222") {
        t.Fatalf("expected +254700111222 to remain suppressed after loadState")
    }

    quarantined, bounceRate := dstTracker.IsQuarantined("bounced.example.co.ke")
    if !quarantined || bounceRate != 100.0 {
        t.Fatalf("expected bounced.example.co.ke quarantined with 100%% bounce rate, got quarantined=%v rate=%.2f", quarantined, bounceRate)
    }

    entries, crmSyncs := dstAudit.Snapshot()
    if len(entries) != 1 || entries[0].Target != "+254700111222" || entries[0].Outcome != "suppressed" {
        t.Fatalf("unexpected restored audit entries: %+v", entries)
    }
    if len(crmSyncs) != 1 || crmSyncs[0].Contact != "+254700111222" || crmSyncs[0].Event != "opted_out" {
        t.Fatalf("unexpected restored CRM syncs: %+v", crmSyncs)
    }
}
