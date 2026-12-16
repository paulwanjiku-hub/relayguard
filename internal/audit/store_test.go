package audit

import "testing"

func TestRecordEventAndSnapshot(t *testing.T) {
    s := NewStore(10)

    s.RecordEvent("opt_out", "+254700111222", "suppressed", "Received STOP")
    s.RecordEvent("sms_send", "+254700111222", "blocked", "Recipient opted out via STOP")

    entries, crmSyncs := s.Snapshot()
    if len(entries) != 2 {
        t.Fatalf("expected 2 audit entries, got %d", len(entries))
    }
    if entries[0].Category != "opt_out" || entries[0].Target != "+254700111222" || entries[0].Outcome != "suppressed" {
        t.Fatalf("unexpected first audit entry: %+v", entries[0])
    }
    if len(crmSyncs) != 0 {
        t.Fatalf("expected 0 CRM syncs initially, got %d", len(crmSyncs))
    }
}

func TestRecordCRMSyncAndExportRestore(t *testing.T) {
    src := NewStore(20)
    src.RecordEvent("delivery_webhook", "example.co.ke", "bounced", "550 user unknown")
    src.RecordCRMSync("user@example.co.ke", "bounced", "hubspot_contacts_mock")

    exportedEntries, exportedSyncs := src.ExportState()
    if len(exportedEntries) != 1 || len(exportedSyncs) != 1 {
        t.Fatalf("expected 1 exported entry and 1 exported CRM sync, got %d and %d", len(exportedEntries), len(exportedSyncs))
    }

    dst := NewStore(20)
    dst.RestoreState(exportedEntries, exportedSyncs)

    entries, crmSyncs := dst.Snapshot()
    if len(entries) != 1 || entries[0].Target != "example.co.ke" {
        t.Fatalf("unexpected restored audit entries: %+v", entries)
    }
    if len(crmSyncs) != 1 || crmSyncs[0].Contact != "user@example.co.ke" || crmSyncs[0].Event != "bounced" {
        t.Fatalf("unexpected restored CRM syncs: %+v", crmSyncs)
    }
}
