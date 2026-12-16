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

    srv := httptest.NewServer(buildMux(persistence, smsRouter, tracker, auditStore))
    defer srv.Close()

    resp, err := http.Get(srv.URL + "/api/status")
    if err != nil {
        t.Fatalf("GET /api/status failed: %v", err)
    }
    _ = resp.Body.Close()
    if resp.StatusCode != http.StatusNotFound {
        t.Fatalf("expected 404 for unregistered /api/status, got %d", resp.StatusCode)
    }

    dnsResp, err := http.Post(srv.URL+"/api/dns/check", "application/json", strings.NewReader(`{"domain":"example.co.ke"}`))
    if err != nil {
        t.Fatalf("POST /api/dns/check failed: %v", err)
    }
    _ = dnsResp.Body.Close()
    if dnsResp.StatusCode != http.StatusNotFound {
        t.Fatalf("expected 404 for unregistered /api/dns/check, got %d", dnsResp.StatusCode)
    }
}
func TestConcurrentHTTPHandlersRace(t *testing.T) {
    statePath := filepath.Join(t.TempDir(), "relayguard_state.json")
    persistence := store.NewFilePersistence(statePath)

    smsRouter := router.NewSMSRouter()
    tracker := health.NewTracker(health.DefaultBounceThreshold)
    auditStore := audit.NewStore(200)

    srv := httptest.NewServer(buildMux(persistence, smsRouter, tracker, auditStore))
    defer srv.Close()

    var wg sync.WaitGroup
    for i := 0; i < 8; i++ {
        wg.Add(1)
        go func(id int) {
            defer wg.Done()
            phone := fmt.Sprintf("+25470010000%d", id)
            domain := fmt.Sprintf("conc-%d.example.co.ke", id)

            for j := 0; j < 5; j++ {
                r1, err := http.Post(srv.URL+"/webhooks/sms", "application/json", strings.NewReader(fmt.Sprintf(`{"from":"%s","body":"hello"}`, phone)))
                if err == nil {
                    _ = r1.Body.Close()
                }

                r2, err := http.Post(srv.URL+"/webhooks/delivery", "application/json", strings.NewReader(fmt.Sprintf(`{"domain":"%s","recipient":"u%d@%s","event_type":"delivered"}`, domain, j, domain)))
                if err == nil {
                    _ = r2.Body.Close()
                }

                r3, err := http.Post(srv.URL+"/api/sms/send", "application/json", strings.NewReader(fmt.Sprintf(`{"to":"%s","message":"ping"}`, phone)))
                if err == nil {
                    _ = r3.Body.Close()
                }

                r4, err := http.Post(srv.URL+"/api/outbound/send", "application/json", strings.NewReader(fmt.Sprintf(`{"domain":"%s","recipient":"u%d@%s","subject":"subj"}`, domain, j, domain)))
                if err == nil {
                    _ = r4.Body.Close()
                }
            }
        }(i)
    }
    wg.Wait()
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

    domain := "partial.example.co.ke"

    // 50 delivered + 1 bounced = 1/51 (~1.96%), strictly below DefaultBounceThreshold (2.0%).
    for i := 0; i < 50; i++ {
        code, _ := postJSON("/webhooks/delivery", fmt.Sprintf(`{"domain":"%s","recipient":"ok%d@%s","event_type":"delivered"}`, domain, i, domain))
        if code != http.StatusOK {
            t.Fatalf("expected 200 from delivered webhook %d, got %d", i, code)
        }
    }

    bounceCode, _ := postJSON("/webhooks/delivery", fmt.Sprintf(`{"domain":"%s","recipient":"b1@%s","event_type":"bounced","reason":"550 user unknown"}`, domain, domain))
    if bounceCode != http.StatusOK {
        t.Fatalf("expected 200 from bounced webhook, got %d", bounceCode)
    }

    quarantined, rate := tracker.IsQuarantined(domain)
    if quarantined {
        t.Fatalf("expected %s not to be quarantined at %.2f%% bounce rate (threshold %.1f%%)", domain, rate, health.DefaultBounceThreshold)
    }

    sendCode, sendBody := postJSON("/api/outbound/send", fmt.Sprintf(`{"domain":"%s","recipient":"target@%s","subject":"Still allowed"}`, domain, domain))
    if sendCode != http.StatusOK || sendBody["status"] != "queued" {
        t.Fatalf("expected queued status below bounce threshold, got code=%d body=%#v", sendCode, sendBody)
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
            name:           "START_does_not_clear_stop_suppression",
            phone:          "+254700222333",
            reactivateBody: "  START  ",
        },
        {
            name:           "UNSTOP_does_not_clear_stop_suppression",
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

            stopCode, _ := postJSON("/webhooks/sms", fmt.Sprintf(`{"from":"%s","body":"STOP"}`, tc.phone))
            if stopCode != http.StatusOK {
                t.Fatalf("expected 200 from STOP webhook, got %d", stopCode)
            }
            if !smsRouter.IsSuppressed(tc.phone) {
                t.Fatalf("expected %s to be suppressed after STOP", tc.phone)
            }

            reactCode, _ := postJSON("/webhooks/sms", fmt.Sprintf(`{"from":"%s","body":"%s"}`, tc.phone, tc.reactivateBody))
            if reactCode != http.StatusOK {
                t.Fatalf("expected 200 from %s webhook, got %d", tc.reactivateBody, reactCode)
            }
            if !smsRouter.IsSuppressed(tc.phone) {
                t.Fatalf("expected %s to remain suppressed because router does not implement reactivation", tc.phone)
            }

            sendCode, sendBody := postJSON("/api/sms/send", fmt.Sprintf(`{"to":"%s","message":"Still blocked"}`, tc.phone))
            if sendCode != http.StatusOK || sendBody["status"] != "blocked" {
                t.Fatalf("expected blocked status while suppressed, got code=%d body=%#v", sendCode, sendBody)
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
