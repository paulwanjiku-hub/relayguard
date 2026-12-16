package router

import (
    "bytes"
    "encoding/json"
    "errors"
    "fmt"
    "io"
    "net/http"
    "net/url"
    "os"
    "regexp"
    "strings"
    "sync"
    "time"
)

var e164Regex = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

type SMSRequest struct {
    To      string `json:"to"`
    Message string `json:"message"`
}

type SMSResponse struct {
    Status   string `json:"status"`
    Provider string `json:"provider"`
    Mode     string `json:"mode"`
    To       string `json:"to"`
    Details  string `json:"details"`
}

type SMSRouter struct {
    mu          sync.RWMutex
    suppressed  map[string]bool
    primaryDown bool
    atUsername  string
    atAPIKey    string
    atSenderID  string
    httpClient  *http.Client
    atEndpoint  string
}

func NewSMSRouter() *SMSRouter {
    return &SMSRouter{
        suppressed:  make(map[string]bool),
        primaryDown: false,
        atUsername:  strings.TrimSpace(os.Getenv("AT_USERNAME")),
        atAPIKey:    strings.TrimSpace(os.Getenv("AT_API_KEY")),
        atSenderID:  strings.TrimSpace(os.Getenv("AT_SENDER_ID")),
        httpClient:  &http.Client{Timeout: 5 * time.Second},
        atEndpoint:  "https://api.sandbox.africastalking.com/version1/messaging",
    }
}

func (r *SMSRouter) HasSandboxCredentials() bool {
    return r.atUsername != "" && r.atAPIKey != ""
}

func (r *SMSRouter) ToggleOutage() bool {
    r.mu.Lock()
    defer r.mu.Unlock()
    r.primaryDown = !r.primaryDown
    return r.primaryDown
}

func (r *SMSRouter) SetPrimaryDown(down bool) {
    r.mu.Lock()
    defer r.mu.Unlock()
    r.primaryDown = down
}

func (r *SMSRouter) IsPrimaryDown() bool {
    r.mu.RLock()
    defer r.mu.RUnlock()
    return r.primaryDown
}

func (r *SMSRouter) OptOut(number string) {
    clean := strings.TrimSpace(number)
    if clean == "" {
        return
    }
    r.mu.Lock()
    defer r.mu.Unlock()
    r.suppressed[clean] = true
}

func (r *SMSRouter) OptIn(number string) {
    clean := strings.TrimSpace(number)
    if clean == "" {
        return
    }
    r.mu.Lock()
    defer r.mu.Unlock()
    delete(r.suppressed, clean)
}

func (r *SMSRouter) IsSuppressed(number string) bool {
    clean := strings.TrimSpace(number)
    r.mu.RLock()
    defer r.mu.RUnlock()
    return r.suppressed[clean]
}

func (r *SMSRouter) SuppressedNumbers() []string {
    r.mu.RLock()
    defer r.mu.RUnlock()
    out := make([]string, 0, len(r.suppressed))
    for k := range r.suppressed {
        out = append(out, k)
    }
    return out
}

func (r *SMSRouter) Send(req SMSRequest) (SMSResponse, error) {
    to := strings.TrimSpace(req.To)
    msg := strings.TrimSpace(req.Message)

    if !e164Regex.MatchString(to) {
        return SMSResponse{}, errors.New("recipient must be a valid E.164 phone number (e.g. +254712345678)")
    }
    if msg == "" {
        return SMSResponse{}, errors.New("message body is required")
    }
    if r.IsSuppressed(to) {
        return SMSResponse{
            Status:   "blocked",
            Provider: "suppression_store",
            Mode:     "enforced",
            To:       to,
            Details:  "Recipient opted out via STOP",
        }, nil
    }

    if r.IsPrimaryDown() {
        return SMSResponse{
            Status:   "sent_failover",
            Provider: "backup_twilio_sandbox",
            Mode:     "simulated_failover",
            To:       to,
            Details:  fmt.Sprintf("Primary outage active; routed %d chars via backup provider", len(msg)),
        }, nil
    }

    if !r.HasSandboxCredentials() {
        return SMSResponse{
            Status:   "sent",
            Provider: "primary_africastalking_sandbox",
            Mode:     "dry_run",
            To:       to,
            Details:  fmt.Sprintf("Dry-run dispatched %d chars (set AT_USERNAME and AT_API_KEY for live sandbox)", len(msg)),
        }, nil
    }

    form := url.Values{}
    form.Set("username", r.atUsername)
    form.Set("to", to)
    form.Set("message", msg)
    if r.atSenderID != "" {
        form.Set("from", r.atSenderID)
    }

    httpReq, err := http.NewRequest(http.MethodPost, r.atEndpoint, strings.NewReader(form.Encode()))
    if err != nil {
        return SMSResponse{}, err
    }
    httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
    httpReq.Header.Set("Accept", "application/json")
    httpReq.Header.Set("apiKey", r.atAPIKey)

    httpResp, err := r.httpClient.Do(httpReq)
    if err != nil {
        return SMSResponse{}, fmt.Errorf("Africa's Talking request failed: %w", err)
    }
    defer httpResp.Body.Close()

    bodyBytes, err := io.ReadAll(httpResp.Body)
    if err != nil {
        return SMSResponse{}, err
    }

    if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
        return SMSResponse{}, fmt.Errorf("Africa's Talking HTTP %d: %s", httpResp.StatusCode, strings.TrimSpace(string(bodyBytes)))
    }

    var parsed map[string]any
    _ = json.Unmarshal(bodyBytes, &parsed)

    return SMSResponse{
        Status:   "sent",
        Provider: "primary_africastalking_sandbox",
        Mode:     "sandbox_live",
        To:       to,
        Details:  fmt.Sprintf("Dispatched %d chars via Africa's Talking sandbox", len(msg)),
    }, nil
}

func (r *SMSRouter) ExportSuppressed() []string {
    r.mu.RLock()
    defer r.mu.RUnlock()

    out := make([]string, 0, len(r.suppressed))
    for num, isSuppressed := range r.suppressed {
        if isSuppressed {
            out = append(out, num)
        }
    }
    return out
}

func (r *SMSRouter) RestoreSuppressed(numbers []string) {
    r.mu.Lock()
    defer r.mu.Unlock()

    if r.suppressed == nil {
        r.suppressed = make(map[string]bool)
    }
    for _, raw := range numbers {
        trimmed := strings.TrimSpace(raw)
        if trimmed != "" {
            r.suppressed[trimmed] = true
        }
    }
}

// Helper kept in case external callers inspect JSON payloads or bytes.
var _ = bytes.NewReader
