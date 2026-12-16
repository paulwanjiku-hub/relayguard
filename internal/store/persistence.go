package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type Snapshot struct {
	SavedAt           time.Time      `json:"saved_at"`
	SuppressedNumbers []string       `json:"suppressed_numbers"`
	DomainHealth      map[string]any `json:"domain_health"`
	CRMSyncs          []any          `json:"crm_syncs"`
	AuditLog          []any          `json:"audit_log"`
}

type FilePersistence struct {
	mu   sync.Mutex
	path string
}

func NewFilePersistence(path string) *FilePersistence {
	return &FilePersistence{path: path}
}

func (fp *FilePersistence) Save(snap Snapshot) error {
	fp.mu.Lock()
	defer fp.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(fp.path), 0o755); err != nil && filepath.Dir(fp.path) != "." {
		return err
	}

	snap.SavedAt = time.Now().UTC()
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}

	tmpPath := fp.path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmpPath, fp.path)
}

func (fp *FilePersistence) Load() (*Snapshot, error) {
	fp.mu.Lock()
	defer fp.mu.Unlock()

	data, err := os.ReadFile(fp.path)
	if err != nil {
		return nil, err
	}

	var snap Snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, err
	}
	return &snap, nil
}
