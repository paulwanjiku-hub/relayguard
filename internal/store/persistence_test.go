package store

import (
    "errors"
    "os"
    "path/filepath"
    "testing"
)

func TestLoadMissingFileReturnsErrNotExist(t *testing.T) {
    missingPath := filepath.Join(t.TempDir(), "does_not_exist_state.json")
    fp := NewFilePersistence(missingPath)

    snap, err := fp.Load()
    if err == nil {
        t.Fatalf("expected error when loading missing file, got nil (snapshot: %+v)", snap)
    }
    if !errors.Is(err, os.ErrNotExist) {
        t.Fatalf("expected os.ErrNotExist, got: %v", err)
    }
}

func TestSaveAndLoadRoundTrip(t *testing.T) {
    dir := t.TempDir()
    statePath := filepath.Join(dir, "nested", "relayguard_state.json")
    fp := NewFilePersistence(statePath)

    input := Snapshot{
        SuppressedNumbers: []string{"+254712345678", "+254798765432"},
        DomainHealth: map[string]any{
            "mail.example.co.ke": map[string]any{
                "domain":      "mail.example.co.ke",
                "quarantined": true,
            },
        },
        CRMSyncs: []any{
            map[string]any{
                "contact":    "+254712345678",
                "event":      "opted_out",
                "crm_target": "hubspot_contacts_mock",
                "status":     "synced_simulated",
            },
        },
        AuditLog: []any{
            map[string]any{
                "category": "opt_out",
                "target":   "+254712345678",
                "outcome":  "suppressed",
            },
        },
    }

    if err := fp.Save(input); err != nil {
        t.Fatalf("Save failed: %v", err)
    }

    if _, err := os.Stat(statePath); err != nil {
        t.Fatalf("expected persisted file at %s, stat error: %v", statePath, err)
    }
    if _, err := os.Stat(statePath + ".tmp"); !errors.Is(err, os.ErrNotExist) {
        t.Fatalf("expected temp file %s.tmp to be renamed away, stat error: %v", statePath, err)
    }

    loaded, err := fp.Load()
    if err != nil {
        t.Fatalf("Load failed: %v", err)
    }
    if loaded.SavedAt.IsZero() {
        t.Fatalf("expected SavedAt timestamp to be populated on Save")
    }
    if len(loaded.SuppressedNumbers) != 2 || loaded.SuppressedNumbers[0] != "+254712345678" || loaded.SuppressedNumbers[1] != "+254798765432" {
        t.Fatalf("unexpected SuppressedNumbers: %#v", loaded.SuppressedNumbers)
    }
    if len(loaded.DomainHealth) != 1 || loaded.DomainHealth["mail.example.co.ke"] == nil {
        t.Fatalf("unexpected DomainHealth: %#v", loaded.DomainHealth)
    }
    if len(loaded.CRMSyncs) != 1 {
        t.Fatalf("unexpected CRMSyncs count: %d", len(loaded.CRMSyncs))
    }
    if len(loaded.AuditLog) != 1 {
        t.Fatalf("unexpected AuditLog count: %d", len(loaded.AuditLog))
    }
}

func TestLoadInvalidJSONReturnsError(t *testing.T) {
    badPath := filepath.Join(t.TempDir(), "corrupt_state.json")
    if err := os.WriteFile(badPath, []byte("{not valid json"), 0o600); err != nil {
        t.Fatalf("failed to write corrupt file: %v", err)
    }

    fp := NewFilePersistence(badPath)
    if _, err := fp.Load(); err == nil {
        t.Fatalf("expected error when loading invalid JSON, got nil")
    }
}
