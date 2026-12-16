package main

import (
    "encoding/json"
    "net/http"
    "net/http/httptest"
    "path/filepath"
    "strings"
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

func TestEndToEndHTTPHandlers(t *testing.T) {
    statePath := filepath.Join(t.TempDir(), "relayguard_state.json")
    persistence := store.NewFilePersistence(statePath)

    smsRouter := router.NewSMSRouter()
    tracker := health.NewTracker(health.DefaultBounceThreshold)
    auditStore := audit.NewStore(100)

    srv1 := httptest.NewServer(buildMux(persistence, smsRouter, tracker, auditStore))

    postJSON := func(baseURL, path, body string) *http.Response {
        t.Helper()
        resp, err := http.Post(baseURL+path, "application/json", strings.NewReader(body))
        if err != nil {
            t.Fatalf("POST %s failed: %v", path, err)
        }
        return resp
    }

    // 1. Trigger STOP webhook for +254700111222
    resp := postJSON(srv1.URL, "/webhooks/sms", `{"from":"+254700111222","body":"STOP"}`)
    resp.Body.Close()
    if resp.StatusCode != http.StatusOK {
        t.Fatalf("expected 200 from /webhooks/sms, got %d", resp.StatusCode)
    }

    // 2. Trigger bounced delivery webhook to quarantine domain
    resp = postJSON(srv1.URL, "/webhooks/delivery", `{"domain":"bounced.example.co.ke","recipient":"user@bounced.example.co.ke","event_type":"bounced","reason":"550 mailbox unavailable"}`)
    resp.Body.Close()
    if resp.StatusCode != http.StatusOK {
        t.Fatalf("expected 200 from /webhooks/delivery, got %d", resp.StatusCode)
    }

    // Stop first server instance before spinning up the restarted instance
    srv1.Close()

    // 3. Spin up second server instance with fresh stores and loadState from disk
    restartedPersistence := store.NewFilePersistence(statePath)
    restartedRouter := router.NewSMSRouter()
    restartedTracker := health.NewTracker(health.DefaultBounceThreshold)
    restartedAudit := audit.NewStore(100)
    loadState(restartedPersistence, restartedRouter, restartedTracker, restartedAudit)

    srv2 := httptest.NewServer(buildMux(restartedPersistence, restartedRouter, restartedTracker, restartedAudit))
    defer srv2.Close()

    // 4. Verify /api/sms/send still blocks the suppressed recipient after restart
    resp = postJSON(srv2.URL, "/api/sms/send", `{"to":"+254700111222","message":"Test SMS after restart"}`)
    var smsBody map[string]any
    _ = json.NewDecoder(resp.Body).Decode(&smsBody)
    resp.Body.Close()
    if smsBody["status"] != "blocked" {
        t.Fatalf("expected /api/sms/send status=blocked after restart, got %#v", smsBody)
    }

    // 5. Verify /api/outbound/send still returns 403 for the quarantined domain after restart
    resp = postJSON(srv2.URL, "/api/outbound/send", `{"domain":"bounced.example.co.ke","recipient":"user@bounced.example.co.ke","subject":"Test after restart"}`)
    var outBody map[string]any
    _ = json.NewDecoder(resp.Body).Decode(&outBody)
    resp.Body.Close()
    if resp.StatusCode != http.StatusForbidden || outBody["reason"] != "domain_quarantined" {
        t.Fatalf("expected 403 domain_quarantined after restart, got status=%d body=%#v", resp.StatusCode, outBody)
    }
}

func TestHTTPMethodAndPayloadValidation(t *testing.T) {
    statePath := filepath.Join(t.TempDir(), "relayguard_state.json")
    persistence := store.NewFilePersistence(statePath)

    smsRouter := router.NewSMSRouter()
    tracker := health.NewTracker(health.DefaultBounceThreshold)
    auditStore := audit.NewStore(100)

    srv := httptest.NewServer(buildMux(persistence, smsRouter, tracker, auditStore))
    defer srv.Close()

    endpoints := []string{
        "/webhooks/sms",
        "/webhooks/delivery",
        "/api/sms/send",
        "/api/outbound/send",
    }

    for _, path := range endpoints {
        t.Run("GET_"+path, func(t *testing.T) {
            resp, err := http.Get(srv.URL + path)
            if err != nil {
                t.Fatalf("GET %s failed: %v", path, err)
            }
            resp.Body.Close()
            if resp.StatusCode != http.StatusMethodNotAllowed {
                t.Fatalf("expected 405 Method Not Allowed for GET %s, got %d", path, resp.StatusCode)
            }
        })

        t.Run("InvalidJSON_"+path, func(t *testing.T) {
            resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader(`{"invalid": json`))
            if err != nil {
                t.Fatalf("POST invalid JSON %s failed: %v", path, err)
            }
            resp.Body.Close()
            if resp.StatusCode != http.StatusBadRequest {
                t.Fatalf("expected 400 Bad Request for invalid JSON on %s, got %d", path, resp.StatusCode)
            }
        })
    }
}

func TestStatusAndDNSCheckEndpoints(t *testing.T) {
    statePath := filepath.Join(t.TempDir(), "relayguard_state.json")
    persistence := store.NewFilePersistence(statePath)

    smsRouter := router.NewSMSRouter()
    tracker := health.NewTracker(health.DefaultBounceThreshold)
    auditStore := audit.NewStore(100)

    smsRouter.OptOut("+254700111222")
    if _, err := tracker.Record(health.DeliveryEvent{
        Domain:    "bounced.example.co.ke",
        Recipient: "user@bounced.example.co.ke",
        EventType: "bounced",
        Reason:    "550 mailbox unavailable",
    }); err != nil {
        t.Fatalf("failed to record bounce event: %v", err)
    }
    auditStore.RecordEvent("opt_out", "+254700111222", "suppressed", "Received STOP")
    auditStore.RecordCRMSync("+254700111222", "opted_out", "hubspot_contacts_mock")

    srv := httptest.NewServer(buildMux(persistence, smsRouter, tracker, auditStore))
    defer srv.Close()

    t.Run("GET_api_status", func(t *testing.T) {
        resp, err := http.Get(srv.URL + "/api/status")
        if err != nil {
            t.Fatalf("GET /api/status failed: %v", err)
        }
        defer resp.Body.Close()

        if resp.StatusCode != http.StatusOK {
            t.Fatalf("expected 200 from /api/status, got %d", resp.StatusCode)
        }

        var body map[string]any
        if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
            t.Fatalf("failed to decode /api/status JSON: %v", err)
        }
        if len(body) == 0 {
            t.Fatalf("expected non-empty status payload from /api/status")
        }
    })

    t.Run("POST_api_dns_check_missing_domain", func(t *testing.T) {
        resp, err := http.Post(srv.URL+"/api/dns/check", "application/json", strings.NewReader(`{}`))
        if err != nil {
            t.Fatalf("POST /api/dns/check failed: %v", err)
        }
        defer resp.Body.Close()

        if resp.StatusCode != http.StatusBadRequest {
            t.Fatalf("expected 400 for missing domain on /api/dns/check, got %d", resp.StatusCode)
        }
    })

    t.Run("POST_api_dns_check_valid_domain", func(t *testing.T) {
        resp, err := http.Post(srv.URL+"/api/dns/check", "application/json", strings.NewReader(`{"domain":"example.com"}`))
        if err != nil {
            t.Fatalf("POST /api/dns/check failed: %v", err)
        }
        defer resp.Body.Close()

        if resp.StatusCode != http.StatusOK {
            t.Fatalf("expected 200 for valid domain on /api/dns/check, got %d", resp.StatusCode)
        }

        var body map[string]any
        if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
            t.Fatalf("failed to decode /api/dns/check JSON: %v", err)
        }
        if body["domain"] != "example.com" && body["Domain"] != "example.com" {
            t.Fatalf("expected domain example.com in /api/dns/check response, got %#v", body)
        }
    })
}
