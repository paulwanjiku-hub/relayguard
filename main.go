package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"

	"relayguard/internal/audit"
	"relayguard/internal/dns"
	"relayguard/internal/health"
	"relayguard/internal/router"
	"relayguard/internal/store"
)

type webhookSMSRequest struct {
	From string `json:"from"`
	Body string `json:"body"`
}

type sendSMSPayload struct {
	To            string `json:"to"`
	Message       string `json:"message"`
	SendingDomain string `json:"sending_domain"`
}

type outboundRequest struct {
	Domain    string `json:"domain"`
	Recipient string `json:"recipient"`
	Subject   string `json:"subject"`
}

func main() {
	dnsChecker := dns.NewChecker()
	smsRouter := router.NewSMSRouter()
	healthTracker := health.NewTracker(health.DefaultBounceThreshold)
	auditStore := audit.NewStore(200)

	statePath := strings.TrimSpace(os.Getenv("RELAYGUARD_STATE_FILE"))
	if statePath == "" {
		statePath = "relayguard_state.json"
	}
	persistence := store.NewFilePersistence(statePath)
	loadState(persistence, smsRouter, healthTracker, auditStore)

	http.HandleFunc("/api/dns", requireAPIKey(func(w http.ResponseWriter, r *http.Request) {
		domain := strings.TrimSpace(r.URL.Query().Get("domain"))
		if domain == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "domain query parameter is required"})
			return
		}

		res := dnsChecker.Check(domain)
		quarantined, bounceRate := healthTracker.IsQuarantined(domain)

		writeJSON(w, http.StatusOK, map[string]any{
			"domain":          res.Domain,
			"has_mx":          res.HasMX,
			"has_spf":         res.HasSPF,
			"spf_record":      res.SPFRecord,
			"has_dmarc":       res.HasDMARC,
			"dmarc_record":    res.DMARCRecord,
			"healthy":         res.Healthy && !quarantined,
			"quarantined":     quarantined,
			"bounce_rate_pct": bounceRate,
		})
	}))

	http.HandleFunc("/api/dns/check", requireAPIKey(func(w http.ResponseWriter, r *http.Request) {
		domain := strings.TrimSpace(r.URL.Query().Get("domain"))
		if r.Method == http.MethodPost {
			var body struct {
				Domain string `json:"domain"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
				return
			}
			if strings.TrimSpace(body.Domain) != "" {
				domain = strings.TrimSpace(body.Domain)
			}
		} else if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}

		if domain == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "domain is required"})
			return
		}

		res := dnsChecker.Check(domain)
		quarantined, bounceRate := healthTracker.IsQuarantined(domain)
		writeJSON(w, http.StatusOK, map[string]any{
			"domain":          res.Domain,
			"has_mx":          res.HasMX,
			"has_spf":         res.HasSPF,
			"spf_record":      res.SPFRecord,
			"has_dmarc":       res.HasDMARC,
			"dmarc_record":    res.DMARCRecord,
			"healthy":         res.Healthy && !quarantined,
			"quarantined":     quarantined,
			"bounce_rate_pct": bounceRate,
		})
	}))

	http.HandleFunc("/api/sms/send", requireAPIKey(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}

		var payload sendSMSPayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
			return
		}

		domain := strings.ToLower(strings.TrimSpace(payload.SendingDomain))
		if domain != "" {
			quarantined, bounceRate := healthTracker.IsQuarantined(domain)
			if quarantined {
				reason := fmt.Sprintf("Sending domain %s is quarantined (bounce rate %.2f%%)", domain, bounceRate)
				auditStore.RecordEvent("sms_send", strings.TrimSpace(payload.To), "blocked_domain_quarantine", reason)
				saveState(persistence, smsRouter, healthTracker, auditStore)
				writeJSON(w, http.StatusForbidden, map[string]any{
					"status":          "blocked",
					"reason":          "domain_quarantined",
					"sending_domain":  domain,
					"bounce_rate_pct": bounceRate,
					"details":         reason,
				})
				return
			}
		}

		req := router.SMSRequest{
			To:      payload.To,
			Message: payload.Message,
		}
		resp, err := smsRouter.Send(req)
		if err != nil {
			auditStore.RecordEvent("sms_send", strings.TrimSpace(req.To), "error", err.Error())
			saveState(persistence, smsRouter, healthTracker, auditStore)
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}

		auditStore.RecordEvent("sms_send", resp.To, resp.Status, resp.Provider+" ("+resp.Details+")")
		saveState(persistence, smsRouter, healthTracker, auditStore)
		writeJSON(w, http.StatusOK, resp)
	}))

	http.HandleFunc("/api/sms/toggle-outage", requireAPIKey(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}

		isDown := smsRouter.ToggleOutage()
		stateStr := "recovered"
		if isDown {
			stateStr = "primary_down"
		}
		auditStore.RecordEvent("outage_toggle", "primary_sms_route", stateStr, "Toggled primary outage flag")
		saveState(persistence, smsRouter, healthTracker, auditStore)
		writeJSON(w, http.StatusOK, map[string]bool{"primary_down": isDown})
	}))

	http.HandleFunc("/webhooks/sms", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}

		var req webhookSMSRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
			return
		}

		from := strings.TrimSpace(req.From)
		bodyUpper := strings.ToUpper(strings.TrimSpace(req.Body))
		if bodyUpper == "STOP" || bodyUpper == "UNSUBSCRIBE" {
			smsRouter.OptOut(from)
			auditStore.RecordEvent("opt_out", from, "suppressed", "Received "+bodyUpper)
			auditStore.RecordCRMSync(from, "opted_out", "hubspot_contacts_mock")
			saveState(persistence, smsRouter, healthTracker, auditStore)
			writeJSON(w, http.StatusOK, map[string]string{
				"action": "suppressed",
				"number": from,
			})
			return
		}
		if bodyUpper == "START" || bodyUpper == "UNSTOP" {
			smsRouter.OptIn(from)
			auditStore.RecordEvent("opt_in", from, "active", "Received "+bodyUpper)
			auditStore.RecordCRMSync(from, "opted_in", "hubspot_contacts_mock")
			saveState(persistence, smsRouter, healthTracker, auditStore)
			writeJSON(w, http.StatusOK, map[string]string{
				"action": "reactivated",
				"number": from,
			})
			return
		}

		auditStore.RecordEvent("opt_out", from, "ignored", "Non-stop inbound SMS")
		saveState(persistence, smsRouter, healthTracker, auditStore)
		writeJSON(w, http.StatusOK, map[string]string{
			"action": "ignored",
			"number": from,
		})
	})

	http.HandleFunc("/api/outbound/send", requireAPIKey(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}

		var req outboundRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
			return
		}

		domain := strings.ToLower(strings.TrimSpace(req.Domain))
		recipient := strings.TrimSpace(req.Recipient)
		if domain == "" || recipient == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "domain and recipient are required"})
			return
		}

		quarantined, bounceRate := healthTracker.IsQuarantined(domain)
		if quarantined {
			detail := fmt.Sprintf("Blocked outbound send for quarantined domain %s (%.2f%% bounce rate)", domain, bounceRate)
			auditStore.RecordEvent("outbound_send", recipient, "blocked", detail)
			saveState(persistence, smsRouter, healthTracker, auditStore)
			writeJSON(w, http.StatusForbidden, map[string]any{
				"status":          "blocked",
				"reason":          "domain_quarantined",
				"domain":          domain,
				"recipient":       recipient,
				"bounce_rate_pct": bounceRate,
			})
			return
		}

		auditStore.RecordEvent("outbound_send", recipient, "allowed", "Domain healthy; dispatched via relay")
		saveState(persistence, smsRouter, healthTracker, auditStore)
		writeJSON(w, http.StatusOK, map[string]any{
			"status":          "sent",
			"domain":          domain,
			"recipient":       recipient,
			"bounce_rate_pct": bounceRate,
		})
	}))

	http.HandleFunc("/webhooks/delivery", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}

		var ev health.DeliveryEvent
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
			return
		}

		state, err := healthTracker.Record(ev)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}

		auditStore.RecordEvent("delivery_webhook", state.Domain, strings.ToLower(strings.TrimSpace(ev.EventType)), ev.Reason)
		if strings.EqualFold(strings.TrimSpace(ev.EventType), "bounced") {
			target := strings.TrimSpace(ev.Recipient)
			if target == "" {
				target = state.Domain
			}
			auditStore.RecordCRMSync(target, "bounced", "hubspot_contacts_mock")
		}
		saveState(persistence, smsRouter, healthTracker, auditStore)

		writeJSON(w, http.StatusOK, state)
	})

	http.HandleFunc("/api/status", requireAPIKey(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}

		entries, crmSyncs := auditStore.Snapshot()
		writeJSON(w, http.StatusOK, map[string]any{
			"router": map[string]any{
				"primary_down":        smsRouter.IsPrimaryDown(),
				"sandbox_credentials": smsRouter.HasSandboxCredentials(),
				"suppressed_numbers":  smsRouter.SuppressedNumbers(),
			},
			"domain_health": healthTracker.Snapshot(),
			"crm_syncs":     crmSyncs,
			"audit_log":     entries,
		})
	}))

	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "8080"
	}
	log.Printf("RelayGuard Go engine running on http://localhost:%s", port)
	if err := http.ListenAndServe(":"+port, nil); err != nil {
		log.Fatal(err)
	}
}

func loadState(persistence *store.FilePersistence, smsRouter *router.SMSRouter, healthTracker *health.Tracker, auditStore *audit.Store) {
	if persistence == nil {
		return
	}
	snap, err := persistence.Load()
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("warning: failed to load persisted state: %v", err)
		}
		return
	}
	smsRouter.RestoreSuppressed(snap.SuppressedNumbers)

	if len(snap.DomainHealth) > 0 {
		raw, err := json.Marshal(snap.DomainHealth)
		if err == nil {
			var records map[string]health.DomainHealth
			if err := json.Unmarshal(raw, &records); err == nil {
				healthTracker.RestoreDomainHealth(records)
			}
		}
	}

	var entries []audit.Entry
	if len(snap.AuditLog) > 0 {
		raw, err := json.Marshal(snap.AuditLog)
		if err == nil {
			_ = json.Unmarshal(raw, &entries)
		}
	}

	var crmSyncs []audit.CRMSyncRecord
	if len(snap.CRMSyncs) > 0 {
		raw, err := json.Marshal(snap.CRMSyncs)
		if err == nil {
			_ = json.Unmarshal(raw, &crmSyncs)
		}
	}

	auditStore.RestoreState(entries, crmSyncs)
}

func saveState(persistence *store.FilePersistence, smsRouter *router.SMSRouter, healthTracker *health.Tracker, auditStore *audit.Store) {
	if persistence == nil {
		return
	}
	entries, crmSyncs := auditStore.ExportState()

	domainMapAny := make(map[string]any)
	for k, v := range healthTracker.ExportDomainHealth() {
		domainMapAny[k] = v
	}

	crmAny := make([]any, 0, len(crmSyncs))
	for _, item := range crmSyncs {
		crmAny = append(crmAny, item)
	}

	auditAny := make([]any, 0, len(entries))
	for _, item := range entries {
		auditAny = append(auditAny, item)
	}

	snap := store.Snapshot{
		SuppressedNumbers: smsRouter.ExportSuppressed(),
		DomainHealth:      domainMapAny,
		CRMSyncs:          crmAny,
		AuditLog:          auditAny,
	}
	if err := persistence.Save(snap); err != nil {
		log.Printf("warning: failed to persist state: %v", err)
	}
}

func requireAPIKey(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		expected := strings.TrimSpace(os.Getenv("RELAYGUARD_API_KEY"))
		if expected == "" {
			next(w, r)
			return
		}

		provided := strings.TrimSpace(r.Header.Get("X-API-Key"))
		if provided == "" {
			provided = strings.TrimSpace(r.Header.Get("X-RapidAPI-Proxy-Secret"))
		}
		if provided != expected {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func buildMux(
	persistence *store.FilePersistence,
	smsRouter *router.SMSRouter,
	tracker *health.Tracker,
	auditStore *audit.Store,
) *http.ServeMux {
	mux := http.NewServeMux()
	dnsChecker := dns.NewChecker()

	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		entries, crmSyncs := auditStore.Snapshot()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"router": map[string]any{
				"primary_down":        smsRouter.IsPrimaryDown(),
				"sandbox_credentials": smsRouter.HasSandboxCredentials(),
				"suppressed_numbers":  smsRouter.SuppressedNumbers(),
			},
			"domain_health": tracker.Snapshot(),
			"crm_syncs":     crmSyncs,
			"audit_log":     entries,
		})
	})

	mux.HandleFunc("/api/dns/check", func(w http.ResponseWriter, r *http.Request) {
		domain := strings.TrimSpace(r.URL.Query().Get("domain"))
		if r.Method == http.MethodPost {
			var body struct {
				Domain string `json:"domain"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "invalid json", http.StatusBadRequest)
				return
			}
			if strings.TrimSpace(body.Domain) != "" {
				domain = strings.TrimSpace(body.Domain)
			}
		} else if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if domain == "" {
			http.Error(w, "domain is required", http.StatusBadRequest)
			return
		}
		res := dnsChecker.Check(domain)
		quarantined, bounceRate := tracker.IsQuarantined(domain)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"domain":          res.Domain,
			"has_mx":          res.HasMX,
			"has_spf":         res.HasSPF,
			"spf_record":      res.SPFRecord,
			"has_dmarc":       res.HasDMARC,
			"dmarc_record":    res.DMARCRecord,
			"healthy":         res.Healthy && !quarantined,
			"quarantined":     quarantined,
			"bounce_rate_pct": bounceRate,
		})
	})

	mux.HandleFunc("/webhooks/sms", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var payload struct {
			From string `json:"from"`
			Body string `json:"body"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		bodyClean := strings.ToUpper(strings.TrimSpace(payload.Body))
		if bodyClean == "STOP" {
			smsRouter.OptOut(payload.From)
			auditStore.RecordEvent("opt_out", payload.From, "suppressed", "Received STOP webhook")
			auditStore.RecordCRMSync(payload.From, "opted_out", "hubspot_contacts_mock")
			saveState(persistence, smsRouter, tracker, auditStore)
		} else if bodyClean == "START" || bodyClean == "UNSTOP" {
			smsRouter.OptIn(payload.From)
			auditStore.RecordEvent("opt_in", payload.From, "active", "Received "+bodyClean+" webhook")
			auditStore.RecordCRMSync(payload.From, "opted_in", "hubspot_contacts_mock")
			saveState(persistence, smsRouter, tracker, auditStore)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
	})

	mux.HandleFunc("/webhooks/delivery", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var ev health.DeliveryEvent
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		if _, err := tracker.Record(ev); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		auditStore.RecordEvent("delivery_webhook", ev.Domain, ev.EventType, ev.Reason)
		if strings.EqualFold(ev.EventType, "bounced") {
			auditStore.RecordCRMSync(ev.Recipient, "bounced", "hubspot_contacts_mock")
		}
		saveState(persistence, smsRouter, tracker, auditStore)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "recorded"})
	})

	mux.HandleFunc("/api/sms/send", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			To      string `json:"to"`
			Message string `json:"message"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		if smsRouter.IsSuppressed(req.To) {
			auditStore.RecordEvent("sms_send", req.To, "blocked", "Recipient opted out via STOP")
			saveState(persistence, smsRouter, tracker, auditStore)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":   "blocked",
				"provider": "suppression_store",
				"details":  "Recipient opted out via STOP",
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "sent", "to": req.To})
	})

	mux.HandleFunc("/api/outbound/send", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Domain    string `json:"domain"`
			Recipient string `json:"recipient"`
			Subject   string `json:"subject"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		quarantined, bounceRate := tracker.IsQuarantined(req.Domain)
		if quarantined {
			auditStore.RecordEvent("outbound_send", req.Domain, "blocked", "domain_quarantined")
			saveState(persistence, smsRouter, tracker, auditStore)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":          "blocked",
				"reason":          "domain_quarantined",
				"bounce_rate_pct": bounceRate,
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "queued", "domain": req.Domain})
	})

	return mux
}
