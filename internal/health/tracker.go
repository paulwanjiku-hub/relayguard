package health

import (
    "errors"
    "strings"
    "sync"
    "time"
)

const DefaultBounceThreshold = 2.0 // percent

type DeliveryEvent struct {
    Domain    string `json:"domain"`
    Recipient string `json:"recipient"`
    EventType string `json:"event_type"` // "delivered" or "bounced"
    Reason    string `json:"reason,omitempty"`
}

type DomainHealth struct {
    Domain         string    `json:"domain"`
    Delivered      int       `json:"delivered"`
    Bounced        int       `json:"bounced"`
    TotalEvents    int       `json:"total_events"`
    BounceRatePct  float64   `json:"bounce_rate_pct"`
    Quarantined    bool      `json:"quarantined"`
    QuarantineNote string    `json:"quarantine_note,omitempty"`
    UpdatedAt      time.Time `json:"updated_at"`
}

type Tracker struct {
    mu              sync.RWMutex
    domains         map[string]*DomainHealth
    bounceThreshold float64
}

func NewTracker(bounceThreshold float64) *Tracker {
    if bounceThreshold <= 0 {
        bounceThreshold = DefaultBounceThreshold
    }
    return &Tracker{
        domains:         make(map[string]*DomainHealth),
        bounceThreshold: bounceThreshold,
    }
}

func (t *Tracker) Record(ev DeliveryEvent) (DomainHealth, error) {
    domain := strings.ToLower(strings.TrimSpace(ev.Domain))
    kind := strings.ToLower(strings.TrimSpace(ev.EventType))

    if domain == "" {
        return DomainHealth{}, errors.New("domain is required")
    }
    if kind != "delivered" && kind != "bounced" {
        return DomainHealth{}, errors.New("event_type must be 'delivered' or 'bounced'")
    }

    t.mu.Lock()
    defer t.mu.Unlock()

    h, ok := t.domains[domain]
    if !ok {
        h = &DomainHealth{Domain: domain}
        t.domains[domain] = h
    }

    if kind == "delivered" {
        h.Delivered++
    } else {
        h.Bounced++
    }

    h.TotalEvents = h.Delivered + h.Bounced
    if h.TotalEvents > 0 {
        h.BounceRatePct = (float64(h.Bounced) / float64(h.TotalEvents)) * 100.0
    }

    if h.BounceRatePct > t.bounceThreshold {
        h.Quarantined = true
        h.QuarantineNote = "Bounce rate exceeded 2.0% threshold; outbound throttled/quarantined"
    } else {
        h.Quarantined = false
        h.QuarantineNote = ""
    }
    h.UpdatedAt = time.Now().UTC()

    return *h, nil
}

func (t *Tracker) IsQuarantined(domain string) (bool, float64) {
    clean := strings.ToLower(strings.TrimSpace(domain))
    t.mu.RLock()
    defer t.mu.RUnlock()

    h, ok := t.domains[clean]
    if !ok {
        return false, 0
    }
    return h.Quarantined, h.BounceRatePct
}

func (t *Tracker) Snapshot() []DomainHealth {
    t.mu.RLock()
    defer t.mu.RUnlock()

    out := make([]DomainHealth, 0, len(t.domains))
    for _, h := range t.domains {
        out = append(out, *h)
    }
    return out
}

func (t *Tracker) ExportDomainHealth() map[string]DomainHealth {
    t.mu.RLock()
    defer t.mu.RUnlock()

    out := make(map[string]DomainHealth, len(t.domains))
    for k, h := range t.domains {
        if h != nil {
            out[k] = *h
        }
    }
    return out
}

func (t *Tracker) RestoreDomainHealth(records map[string]DomainHealth) {
    t.mu.Lock()
    defer t.mu.Unlock()

    if t.domains == nil {
        t.domains = make(map[string]*DomainHealth)
    }
    for k, v := range records {
        if v.Domain == "" {
            v.Domain = k
        }
        copyVal := v
        t.domains[k] = &copyVal
    }
}
