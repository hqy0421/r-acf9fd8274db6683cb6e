package transfer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"clausechronicle/internal/model"
)

var ErrStale = errors.New("handoff ledger advanced")

const (
	ModeCertificate = "certificate"
	ModeReopen      = "reopen"
)

// HandoffInput is the client-supplied transfer fact. The statutory acceptance
// facts are derived server-side when the record is accepted.
type HandoffInput struct {
	ID                    string    `json:"id"`
	CaseID                string    `json:"case_id"`
	FromScope             string    `json:"from_scope"`
	ToScope               string    `json:"to_scope"`
	TransferredOn         model.Day `json:"transferred_on"`
	Mode                  string    `json:"mode"`
	OriginalAcceptedOn    model.Day `json:"original_accepted_on,omitempty"`
	OriginalAcceptedScope string    `json:"original_accepted_scope,omitempty"`
	ReopenedOn            model.Day `json:"reopened_on,omitempty"`
	Certificate           string    `json:"certificate,omitempty"`
	Note                  string    `json:"note,omitempty"`
}

// HandoffRecord is the stored transfer fact, ordered per case into a chain.
type HandoffRecord struct {
	HandoffInput
	Sequence      uint64    `json:"sequence"`
	AcceptedOn    model.Day `json:"accepted_on"`
	AcceptedScope string    `json:"accepted_scope"`
}

func validate(input HandoffInput) error {
	if !model.Key(input.ID) || !model.Key(input.CaseID) {
		return model.Invalid("handoff and case identity must be valid keys")
	}
	if len(model.Lineage(input.FromScope)) == 0 || len(model.Lineage(input.ToScope)) == 0 ||
		input.FromScope == input.ToScope {
		return model.Invalid("handoff %q must move between two known jurisdictions", input.ID)
	}
	if !input.TransferredOn.Valid() {
		return model.Invalid("handoff %q needs a valid transfer day", input.ID)
	}
	if len(input.Note) > 300 {
		return model.Invalid("handoff %q note cannot exceed 300 bytes", input.ID)
	}
	if input.Certificate != "" && !model.Key(input.Certificate) {
		return model.Invalid("handoff %q certificate must be a valid key", input.ID)
	}
	switch input.Mode {
	case ModeCertificate:
		if !input.OriginalAcceptedOn.Valid() || len(model.Lineage(input.OriginalAcceptedScope)) == 0 {
			return model.Invalid("certificate handoff %q needs the original acceptance day and jurisdiction", input.ID)
		}
		if input.OriginalAcceptedOn > input.TransferredOn {
			return model.Invalid("original acceptance cannot follow the transfer day")
		}
		if input.ReopenedOn != "" {
			return model.Invalid("certificate handoff %q cannot carry a reopening day", input.ID)
		}
	case ModeReopen:
		if !input.ReopenedOn.Valid() {
			return model.Invalid("reopened handoff %q needs the destination reopening day", input.ID)
		}
		if input.ReopenedOn > input.TransferredOn {
			return model.Invalid("reopening cannot follow the transfer day")
		}
		if input.OriginalAcceptedOn != "" || input.OriginalAcceptedScope != "" {
			return model.Invalid("reopened handoff %q cannot carry original acceptance facts", input.ID)
		}
	default:
		return model.Invalid("handoff mode must be %q or %q", ModeCertificate, ModeReopen)
	}
	return nil
}

// acceptance derives the statutory acceptance facts the destination uses.
// A certificate preserves the original acceptance; a reopening restarts the
// clock at the destination jurisdiction.
func acceptance(input HandoffInput) (model.Day, string) {
	if input.Mode == ModeCertificate {
		return input.OriginalAcceptedOn, input.OriginalAcceptedScope
	}
	return input.ReopenedOn, input.ToScope
}

// Store is a single-writer append-only handoff ledger, mirroring the clause
// ledger's atomic file replacement and optimistic concurrency.
type Store struct {
	mu      sync.RWMutex
	path    string
	records []HandoffRecord
}

func Open(path string) (*Store, error) {
	store := &Store{path: path}
	if path == "" {
		return store, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&store.records); err != nil {
		return nil, fmt.Errorf("read handoff ledger: %w", err)
	}
	if store.records == nil {
		return nil, errors.New("handoff ledger must contain a record array")
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected data after handoff ledger")
	}
	for i, record := range store.records {
		if record.Sequence != uint64(i)+1 || !model.Key(record.ID) || !record.TransferredOn.Valid() {
			return nil, fmt.Errorf("invalid handoff ledger entry %d", i+1)
		}
	}
	return store, nil
}

func (st *Store) Snapshot() []HandoffRecord {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return slices.Clone(st.records)
}

func (st *Store) Append(expected uint64, record HandoffRecord) (HandoffRecord, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if uint64(len(st.records)) != expected {
		return HandoffRecord{}, ErrStale
	}
	records := append(slices.Clone(st.records), record)
	if st.path != "" {
		if err := write(st.path, records); err != nil {
			return HandoffRecord{}, err
		}
	}
	st.records = records
	return record, nil
}

func write(path string, records []HandoffRecord) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".handoffs-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	encodeErr := json.NewEncoder(file).Encode(records)
	var syncErr error
	if encodeErr == nil {
		syncErr = file.Sync()
	}
	if err := errors.Join(encodeErr, syncErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
