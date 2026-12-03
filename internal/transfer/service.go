package transfer

import (
	"encoding/json"
	"slices"

	"clausechronicle/internal/model"
)

type Receipt struct {
	ID       string `json:"id"`
	CaseID   string `json:"case_id"`
	Sequence uint64 `json:"sequence"`
	Replay   bool   `json:"replay"`
}

type BatchResult struct {
	Accepted int       `json:"accepted"`
	Replayed int       `json:"replayed"`
	Receipts []Receipt `json:"receipts"`
}

type Service struct {
	Handoffs *Store
}

func (s Service) Submit(input HandoffInput) (Receipt, HandoffRecord, error) {
	if err := validate(input); err != nil {
		return Receipt{}, HandoffRecord{}, err
	}
	for {
		records := s.Handoffs.Snapshot()
		for _, stored := range records {
			if stored.ID != input.ID {
				continue
			}
			rawStored, _ := json.Marshal(stored.HandoffInput)
			rawIncoming, _ := json.Marshal(input)
			if string(rawStored) != string(rawIncoming) {
				return Receipt{}, HandoffRecord{}, model.Invalid("handoff %q already exists with different content", input.ID)
			}
			return Receipt{ID: stored.ID, CaseID: stored.CaseID, Sequence: stored.Sequence, Replay: true}, stored, nil
		}
		if err := s.checkChain(records, input); err != nil {
			return Receipt{}, HandoffRecord{}, err
		}
		acceptedOn, acceptedScope := acceptance(input)
		record := HandoffRecord{
			HandoffInput:  input,
			Sequence:      uint64(len(records)) + 1,
			AcceptedOn:    acceptedOn,
			AcceptedScope: acceptedScope,
		}
		stored, err := s.Handoffs.Append(uint64(len(records)), record)
		if err == ErrStale {
			continue
		}
		if err != nil {
			return Receipt{}, HandoffRecord{}, err
		}
		return Receipt{ID: record.ID, CaseID: record.CaseID, Sequence: record.Sequence}, stored, nil
	}
}

// checkChain keeps every handoff of a case connected: the origin of a new
// record must be the destination of the case's latest transfer, and the new
// transfer cannot predate it. The first handoff of a case may start anywhere.
func (s Service) checkChain(records []HandoffRecord, input HandoffInput) error {
	var latest *HandoffRecord
	for i := range records {
		if records[i].CaseID == input.CaseID {
			latest = &records[i]
		}
	}
	if latest == nil {
		return nil
	}
	if latest.ToScope != input.FromScope {
		return model.Invalid("handoff %q must continue from %q, the current destination of case %q",
			input.ID, latest.ToScope, input.CaseID)
	}
	if input.TransferredOn < latest.TransferredOn {
		return model.Invalid("handoff %q predates the prior transfer of case %q", input.ID, input.CaseID)
	}
	return nil
}

func (s Service) SubmitBatch(inputs []HandoffInput) (BatchResult, error) {
	if len(inputs) < 1 || len(inputs) > 100 {
		return BatchResult{}, model.Invalid("supply between 1 and 100 handoffs")
	}
	out := BatchResult{Receipts: make([]Receipt, 0, len(inputs))}
	for _, input := range inputs {
		receipt, _, err := s.Submit(input)
		if err != nil {
			return BatchResult{}, err
		}
		if receipt.Replay {
			out.Replayed++
		} else {
			out.Accepted++
		}
		out.Receipts = append(out.Receipts, receipt)
	}
	return out, nil
}

// Chain returns every handoff of a case in chronological sequence order, so a
// historical review sees each jurisdiction-to-jurisdiction handoff.
func (s Service) Chain(caseID string) ([]HandoffRecord, error) {
	if !model.Key(caseID) {
		return nil, model.Invalid("invalid case identity")
	}
	out := []HandoffRecord{}
	for _, record := range s.Handoffs.Snapshot() {
		if record.CaseID == caseID {
			out = append(out, record)
		}
	}
	slices.SortFunc(out, func(a, b HandoffRecord) int {
		if a.Sequence < b.Sequence {
			return -1
		}
		return 1
	})
	return out, nil
}

// Record returns one stored handoff by identity.
func (s Service) Record(id string) (HandoffRecord, bool) {
	for _, record := range s.Handoffs.Snapshot() {
		if record.ID == id {
			return record, true
		}
	}
	return HandoffRecord{}, false
}
