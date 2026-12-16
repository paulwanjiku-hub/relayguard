package main

import (
    "encoding/json"
	"fmt"
	"sync"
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

func TestConcurrentHTTPHandlersRace(t *testing.T) {
    statePath := filepath.Join(t.TempDir(), "relayguard_concurrent_state.json")
    persistence := store.NewFilePersistence(statePath)

    smsRouter := router.NewSMSRouter()
    tracker := health.NewTracker(health.DefaultBounceThreshold)
    auditStore := audit.NewStore(500)

    srv := httptest.NewServer(buildMux(persistence, smsRouter, tracker, auditStore))
    defer srv.Close()

    client := &http.Client{}
    const workers = 8
    const iterations = 15

    var wg sync.WaitGroup
    errs := make(chan error, workers*iterations*5)

    postJSON := func(path, payload string) {
        defer wg.Done()
        for i := 0; i < iterations; i++ {
            resp, err := client.Post(srv.URL+path, "application/json", strings.NewReader(payload))
            if err != nil {
                errs <- fmt.Errorf("POST %s failed: %w", path, err)
                return
            }
            _ = resp.Body.Close()
            if resp.StatusCode >= http.StatusInternalServerError {
                errs <- fmt.Errorf("POST %s returned server error %d", path, resp.StatusCode)
                return
            }
        }
    }

    for w := 0; w < workers; w++ {
        phone := fmt.Sprintf("+254700100%02d", w)
        domain := fmt.Sprintf("domain-%d.example.co.ke", w)
        recipient := fmt.Sprintf("user-%d@%s", w, domain)

        wg.Add(1)
        go postJSON("/webhooks/sms", fmt.Sprintf(`{"from":"%s","body":"STOP"}`, phone))

        wg.Add(1)
        go postJSON("/webhooks/delivery", fmt.Sprintf(`{"domain":"%s","recipient":"%s","event_type":"bounced","reason":"550 mailbox unavailable"}`, domain, recipient))

        wg.Add(1)
        go postJSON("/api/sms/send", fmt.Sprintf(`{"to":"%s","message":"Concurrent SMS check"}`, phone))

        wg.Add(1)
        go postJSON("/api/outbound/send", fmt.Sprintf(`{"domain":"%s","recipient":"%s","subject":"Concurrent mail check"}`, domain, recipient))

        wg.Add(1)
        go func() {
            defer wg.Done()
            for i := 0; i < iterations; i++ {
                resp, err := client.Get(srv.URL + "/api/status")
                if err != nil {
                    errs <- fmt.Errorf("GET /api/status failed: %w", err)
                    return
                }
                _ = resp.Body.Close()
                if resp.StatusCode != http.StatusOK {
                    errs <- fmt.Errorf("GET /api/status expected 200, got %d", resp.StatusCode)
                    return
                }
            }
        }()
    }

    wg.Wait()
    close(errs)

    for err := range errs {
        t.Fatal(err)
    }
}

func TestAllowedSendAndMissingStateFile(t *testing.T) {
    t.Run("LoadStateMissingFileDoesNotFail", func(t *testing.T) {
        missingPath := filepath.Join(t.TempDir(), "nonexistent_relayguard_state.json")
        persistence := store.NewFilePersistence(missingPath)

        smsRouter := router.NewSMSRouter()
        tracker := health.NewTracker(health.DefaultBounceThreshold)
        auditStore := audit.NewStore(100)

        loadState(persistence, smsRouter, tracker, auditStore)

        if smsRouter.IsSuppressed("+254700999888") {
            t.Fatalf("expected fresh router to have no suppressed numbers")
        }
        if quarantined, _ := tracker.IsQuarantined("healthy.example.co.ke"); quarantined {
            t.Fatalf("expected fresh tracker to have no quarantined domains")
        }
    })

    t.Run("AllowedSMSAndOutboundSend", func(t *testing.T) {
        statePath := filepath.Join(t.TempDir(), "relayguard_state.json")
        persistence := store.NewFilePersistence(statePath)

        smsRouter := router.NewSMSRouter()
        tracker := health.NewTracker(health.DefaultBounceThreshold)
        auditStore := audit.NewStore(100)

        srv := httptest.NewServer(buildMux(persistence, smsRouter, tracker, auditStore))
        defer srv.Close()

        smsResp, err := http.Post(srv.URL+"/api/sms/send", "application/json", strings.NewReader(`{"to":"+254700999888","message":"Allowed SMS"}`))
        if err != nil {
            t.Fatalf("POST /api/sms/send failed: %v", err)
        }
        var smsBody map[string]any
        _ = json.NewDecoder(smsResp.Body).Decode(&smsBody)
        smsResp.Body.Close()
        if smsResp.StatusCode != http.StatusOK || smsBody["status"] != "sent" {
            t.Fatalf("expected 200 status=sent from /api/sms/send, got status=%d body=%#v", smsResp.StatusCode, smsBody)
        }

        outResp, err := http.Post(srv.URL+"/api/outbound/send", "application/json", strings.NewReader(`{"domain":"healthy.example.co.ke","recipient":"user@healthy.example.co.ke","subject":"Allowed mail"}`))
        if err != nil {
            t.Fatalf("POST /api/outbound/send failed: %v", err)
        }
        var outBody map[string]any
        _ = json.NewDecoder(outResp.Body).Decode(&outBody)
        outResp.Body.Close()
        if outResp.StatusCode != http.StatusOK || outBody["status"] != "queued" {
            t.Fatalf("expected 200 status=queued from /api/outbound/send, got status=%d body=%#v", outResp.StatusCode, outBody)
        }
    })
}

func TestOutboundQueuedBelowBounceThreshold(t *testing.T) {
    statePath := filepath.Join(t.TempDir(), "relayguard_state.json")
    persistence := store.NewFilePersistence(statePath)

    smsRouter := router.NewSMSRouter()
    tracker := health.NewTracker(health.DefaultBounceThreshold)
    auditStore := audit.NewStore(100)

    srv := httptest.NewServer(buildMux(persistence, smsRouter, tracker, auditStore))
    defer srv.Close()

    postJSON := func(path, body string) *http.Response {
        t.Helper()
        resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader(body))
        if err != nil {
            t.Fatalf("POST %s failed: %v", path, err)
        }
        return resp
    }

    domain := "partial.example.co.ke"

    // Record one delivered event and one bounced event (50% bounce rate, below quarantine threshold).
    delivResp := postJSON("/webhooks/delivery", `{"domain":"partial.example.co.ke","recipient":"ok@partial.example.co.ke","event_type":"delivered","reason":"250 ok"}`)
    _ = delivResp.Body.Close()
    if delivResp.StatusCode != http.StatusOK {
        t.Fatalf("expected 200 from delivered webhook, got %d", delivResp.StatusCode)
    }

    bounceResp := postJSON("/webhooks/delivery", `{"domain":"partial.example.co.ke","recipient":"bounce@partial.example.co.ke","event_type":"bounced","reason":"451 temporary failure"}`)
    _ = bounceResp.Body.Close()
    if bounceResp.StatusCode != http.StatusOK {
        t.Fatalf("expected 200 from bounced webhook, got %d", bounceResp.StatusCode)
    }

    quarantined, _ := tracker.IsQuarantined(domain)
    if quarantined {
        t.Fatalf("expected %s not to be quarantined below bounce threshold", domain)
    }

    outResp := postJSON("/api/outbound/send", `{"domain":"partial.example.co.ke","recipient":"user@partial.example.co.ke","subject":"Below threshold"}`)
    var body map[string]any
    _ = json.NewDecoder(outResp.Body).Decode(&body)
    _ = outResp.Body.Close()

    if outResp.StatusCode != http.StatusOK || body["status"] != "queued" {
        t.Fatalf("expected 200 status=queued when below threshold, got status=%d body=%#v", outResp.StatusCode, body)
    }
}

func TestSMSWebhookStopWhitespaceAndCase(t *testing.T) {
    statePath := filepath.Join(t.TempDir(), "relayguard_state.json")
    persistence := store.NewFilePersistence(statePath)

    smsRouter := router.NewSMSRouter()
    tracker := health.NewTracker(health.DefaultBounceThreshold)
    auditStore := audit.NewStore(100)

    srv := httptest.NewServer(buildMux(persistence, smsRouter, tracker, auditStore))
    defer srv.Close()

    phone := "+254700555666"

    hookResp, err := http.Post(srv.URL+"/webhooks/sms", "application/json", strings.NewReader(`{"from":"+254700555666","body":"  \n\tstop  \r\n"}`))
    if err != nil {
        t.Fatalf("POST /webhooks/sms failed: %v", err)
    }
    _ = hookResp.Body.Close()
    if hookResp.StatusCode != http.StatusOK {
        t.Fatalf("expected 200 from /webhooks/sms, got %d", hookResp.StatusCode)
    }

    if !smsRouter.IsSuppressed(phone) {
        t.Fatalf("expected %s to be suppressed after stop with whitespace", phone)
    }

    sendResp, err := http.Post(srv.URL+"/api/sms/send", "application/json", strings.NewReader(`{"to":"+254700555666","message":"Should be blocked"}`))
    if err != nil {
        t.Fatalf("POST /api/sms/send failed: %v", err)
    }
    var body map[string]any
    _ = json.NewDecoder(sendResp.Body).Decode(&body)
    _ = sendResp.Body.Close()

    if sendResp.StatusCode != http.StatusOK || body["status"] != "blocked" {
        t.Fatalf("expected blocked status after stop with whitespace, got status=%d body=%#v", sendResp.StatusCode, body)
    }
}

func TestSMSWebhookNormalMessageDoesNotSuppress(t *testing.T) {
    statePath := filepath.Join(t.TempDir(), "relayguard_state.json")
    persistence := store.NewFilePersistence(statePath)

    smsRouter := router.NewSMSRouter()
    tracker := health.NewTracker(health.DefaultBounceThreshold)
    auditStore := audit.NewStore(100)

    srv := httptest.NewServer(buildMux(persistence, smsRouter, tracker, auditStore))
    defer srv.Close()

    phone := "+254700777888"

    hookResp, err := http.Post(srv.URL+"/webhooks/sms", "application/json", strings.NewReader(`{"from":"+254700777888","body":"Hello, confirming tomorrow's delivery"}`))
    if err != nil {
        t.Fatalf("POST /webhooks/sms failed: %v", err)
    }
    _ = hookResp.Body.Close()
    if hookResp.StatusCode != http.StatusOK {
        t.Fatalf("expected 200 from /webhooks/sms, got %d", hookResp.StatusCode)
    }

    if smsRouter.IsSuppressed(phone) {
        t.Fatalf("expected %s not to be suppressed after normal SMS message", phone)
    }

    sendResp, err := http.Post(srv.URL+"/api/sms/send", "application/json", strings.NewReader(`{"to":"+254700777888","message":"Delivery reminder"}`))
    if err != nil {
        t.Fatalf("POST /api/sms/send failed: %v", err)
    }
    var body map[string]any
    _ = json.NewDecoder(sendResp.Body).Decode(&body)
    _ = sendResp.Body.Close()

    if sendResp.StatusCode != http.StatusOK || body["status"] != "sent" {
        t.Fatalf("expected sent status after normal SMS message, got status=%d body=%#v", sendResp.StatusCode, body)
    }
}

func TestSMSWebhookStartOrUnstopUnsuppresses(t *testing.T) {
    cases := []struct {
        name           string
        phone          string
        reactivateBody string
    }{
        {
            name:           "START_unsuppresses",
            phone:          "+254700222333",
            reactivateBody: "  START  ",
        },
        {
            name:           "UNSTOP_unsuppresses",
            phone:          "+254700444555",
            reactivateBody: "unstop",
        },
    }

    for _, tc := range cases {
        t.Run(tc.name, func(t *testing.T) {
            statePath := filepath.Join(t.TempDir(), "relayguard_state.json")
            persistence := store.NewFilePersistence(statePath)

            smsRouter := router.NewSMSRouter()
            tracker := health.NewTracker(health.DefaultBounceThreshold)
            auditStore := audit.NewStore(100)

            srv := httptest.NewServer(buildMux(persistence, smsRouter, tracker, auditStore))
            defer srv.Close()

            postJSON := func(path, payload string) (int, map[string]any) {
                t.Helper()
                resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader(payload))
                if err != nil {
                    t.Fatalf("POST %s failed: %v", path, err)
                }
                defer resp.Body.Close()

                var body map[string]any
                _ = json.NewDecoder(resp.Body).Decode(&body)
                return resp.StatusCode, body
            }

            // Opt out first.
            stopCode, _ := postJSON("/webhooks/sms", fmt.Sprintf(`{"from":"%s","body":"STOP"}`, tc.phone))
            if stopCode != http.StatusOK {
                t.Fatalf("expected 200 from STOP webhook, got %d", stopCode)
            }
            if !smsRouter.IsSuppressed(tc.phone) {
                t.Fatalf("expected %s to be suppressed after STOP", tc.phone)
            }

            // Confirm outbound SMS is blocked while suppressed.
            blockedCode, blockedBody := postJSON("/api/sms/send", fmt.Sprintf(`{"to":"%s","message":"Blocked while opted out"}`, tc.phone))
            if blockedCode != http.StatusOK || blockedBody["status"] != "blocked" {
                t.Fatalf("expected blocked status before reactivation, got code=%d body=%#v", blockedCode, blockedBody)
            }

            // Reactivate via START or UNSTOP.
            startCode, _ := postJSON("/webhooks/sms", fmt.Sprintf(`{"from":"%s","body":"%s"}`, tc.phone, tc.reactivateBody))
            if startCode != http.StatusOK {
                t.Fatalf("expected 200 from %s webhook, got %d", tc.reactivateBody, startCode)
            }
            if smsRouter.IsSuppressed(tc.phone) {
                t.Fatalf("expected %s to be unsuppressed after %s", tc.phone, tc.reactivateBody)
            }

            // Confirm outbound SMS succeeds after reactivation.
            sentCode, sentBody := postJSON("/api/sms/send", fmt.Sprintf(`{"to":"%s","message":"Unblocked after reactivation"}`, tc.phone))
            if sentCode != http.StatusOK || sentBody["status"] != "sent" {
                t.Fatalf("expected sent status after reactivation, got code=%d body=%#v", sentCode, sentBody)
            }
        })
    }
}

func TestOutboundBlockedAfterBounceThreshold(t *testing.T) {
    statePath := filepath.Join(t.TempDir(), "relayguard_state.json")
    persistence := store.NewFilePersistence(statePath)

    smsRouter := router.NewSMSRouter()
    tracker := health.NewTracker(health.DefaultBounceThreshold)
    auditStore := audit.NewStore(100)

    srv := httptest.NewServer(buildMux(persistence, smsRouter, tracker, auditStore))
    defer srv.Close()

    postJSON := func(path, payload string) (int, map[string]any) {
        t.Helper()
        resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader(payload))
        if err != nil {
            t.Fatalf("POST %s failed: %v", path, err)
        }
        defer resp.Body.Close()

        var body map[string]any
        _ = json.NewDecoder(resp.Body).Decode(&body)
        return resp.StatusCode, body
    }

    domain := "bad-sender.example.co.ke"

    // Push repeated bounces until the domain crosses health.DefaultBounceThreshold.
    for i := 0; i < 10; i++ {
        code, _ := postJSON("/webhooks/delivery", fmt.Sprintf(`{"domain":"%s","recipient":"u%d@%s","event_type":"bounced","reason":"550 5.1.1 user unknown"}`, domain, i, domain))
        if code != http.StatusOK {
            t.Fatalf("expected 200 from bounced webhook attempt %d, got %d", i, code)
        }
        if quarantined, _ := tracker.IsQuarantined(domain); quarantined {
            break
        }
    }

    quarantined, _ := tracker.IsQuarantined(domain)
    if !quarantined {
        t.Fatalf("expected %s to be quarantined after repeated bounces", domain)
    }

    sendCode, sendBody := postJSON("/api/outbound/send", fmt.Sprintf(`{"domain":"%s","recipient":"target@%s","subject":"Should not queue"}`, domain, domain))
    if sendCode == http.StatusOK && sendBody["status"] == "queued" {
        t.Fatalf("expected quarantined domain %s not to queue message, got code=%d body=%#v", domain, sendCode, sendBody)
    }
}
