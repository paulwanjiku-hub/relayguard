package audit

import (
	"sync"
	"time"
)

type Entry struct {
	Timestamp time.Time `json:"timestamp"`
	Category  string    `json:"category"` // "sms_send", "opt_out", "delivery_webhook", "outage_toggle"
	Target    string    `json:"target"`
	Outcome   string    `json:"outcome"`
	Details   string    `json:"details,omitempty"`
}

type CRMSyncRecord struct {
	Contact   string    `json:"contact"`
	Event     string    `json:"event"` // "opted_out", "bounced", "delivered"
	CRMTarget string    `json:"crm_target"`
	SyncedAt  time.Time `json:"synced_at"`
	Status    string    `json:"status"` // "synced_simulated"
}

type Store struct {
	mu       sync.RWMutex
	entries  []Entry
	crmSyncs []CRMSyncRecord
	maxItems int
}

func NewStore(maxItems int) *Store {
	if maxItems <= 0 {
		maxItems = 200
	}
	return &Store{
		entries:  make([]Entry, 0, maxItems),
		crmSyncs: make([]CRMSyncRecord, 0, maxItems),
		maxItems: maxItems,
	}
}

func (s *Store) RecordEvent(category, target, outcome, details string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	item := Entry{
		Timestamp: time.Now().UTC(),
		Category:  category,
		Target:    target,
		Outcome:   outcome,
		Details:   details,
	}
	s.entries = append(s.entries, item)
	if len(s.entries) > s.maxItems {
		s.entries = s.entries[len(s.entries)-s.maxItems:]
	}
}

func (s *Store) RecordCRMSync(contact, event, crmTarget string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec := CRMSyncRecord{
		Contact:   contact,
		Event:     event,
		CRMTarget: crmTarget,
		SyncedAt:  time.Now().UTC(),
		Status:    "synced_simulated",
	}
	s.crmSyncs = append(s.crmSyncs, rec)
	if len(s.crmSyncs) > s.maxItems {
		s.crmSyncs = s.crmSyncs[len(s.crmSyncs)-s.maxItems:]
	}
}

func (s *Store) Snapshot() (entries []Entry, crmSyncs []CRMSyncRecord) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entries = make([]Entry, len(s.entries))
	copy(entries, s.entries)

	crmSyncs = make([]CRMSyncRecord, len(s.crmSyncs))
	copy(crmSyncs, s.crmSyncs)
	return entries, crmSyncs
}

func (s *Store) ExportState() ([]Entry, []CRMSyncRecord) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entriesCopy := make([]Entry, len(s.entries))
	copy(entriesCopy, s.entries)

	crmCopy := make([]CRMSyncRecord, len(s.crmSyncs))
	copy(crmCopy, s.crmSyncs)

	return entriesCopy, crmCopy
}

func (s *Store) RestoreState(entries []Entry, crmSyncs []CRMSyncRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()

	maxItems := s.maxItems
	if maxItems <= 0 {
		maxItems = 200
	}

	if len(entries) > maxItems {
		entries = entries[len(entries)-maxItems:]
	}
	s.entries = make([]Entry, len(entries))
	copy(s.entries, entries)

	if len(crmSyncs) > maxItems {
		crmSyncs = crmSyncs[len(crmSyncs)-maxItems:]
	}
	s.crmSyncs = make([]CRMSyncRecord, len(crmSyncs))
	copy(s.crmSyncs, crmSyncs)
}
