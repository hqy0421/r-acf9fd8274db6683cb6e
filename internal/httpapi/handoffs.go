package httpapi

import (
	"net/http"

	"clausechronicle/internal/ledger"
	"clausechronicle/internal/model"
	"clausechronicle/internal/reports"
	"clausechronicle/internal/transfer"
)

func (a api) handoffRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/handoffs", a.submitHandoff)
	mux.HandleFunc("POST /v1/handoffs/batch", a.submitHandoffBatch)
	mux.HandleFunc("GET /v1/cases/{case}/handoffs", a.caseHandoffs)
	mux.HandleFunc("POST /v1/transfer-determinations", a.transferDetermination)
	mux.HandleFunc("POST /v1/transfer-comparisons", a.transferComparison)
}

func (a api) submitHandoff(w http.ResponseWriter, r *http.Request) {
	var input transfer.HandoffInput
	if !read(w, r, &input) {
		return
	}
	receipt, _, err := a.handoffs.Submit(input)
	status := http.StatusCreated
	if receipt.Replay {
		status = http.StatusOK
	}
	reply(w, status, receipt, err)
}

func (a api) submitHandoffBatch(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Handoffs []transfer.HandoffInput `json:"handoffs"`
	}
	if !read(w, r, &request) {
		return
	}
	result, err := a.handoffs.SubmitBatch(request.Handoffs)
	reply(w, http.StatusOK, result, err)
}

func (a api) caseHandoffs(w http.ResponseWriter, r *http.Request) {
	caseID := r.PathValue("case")
	chain, err := a.handoffs.Chain(caseID)
	if err != nil {
		reply(w, 0, nil, err)
		return
	}
	write(w, http.StatusOK, struct {
		CaseID   string                   `json:"case_id"`
		Handoffs []transfer.HandoffRecord `json:"handoffs"`
	}{caseID, chain})
}

func (a api) transferDetermination(w http.ResponseWriter, r *http.Request) {
	var request transfer.DeterminationRequest
	if !read(w, r, &request) {
		return
	}
	snapshot, err := selectSequence(a.ledger.Snapshot(), request.Sequence)
	if err != nil {
		reply(w, 0, nil, err)
		return
	}
	out, err := a.handoffs.Determine(snapshot, request)
	reply(w, http.StatusOK, out, err)
}

func (a api) transferComparison(w http.ResponseWriter, r *http.Request) {
	var request struct {
		HandoffID string            `json:"handoff_id"`
		Clause    string            `json:"clause"`
		Context   model.CaseContext `json:"context"`
	}
	if !read(w, r, &request) {
		return
	}
	out, err := a.handoffs.Compare(a.ledger.Snapshot(), request.HandoffID, request.Clause, request.Context)
	reply(w, http.StatusOK, out, err)
}

// handoffCitation builds the dossier citation block for a handoff when one was
// requested, keeping the dossier and the determination on the same fact.
func (a api) handoffCitation(snapshot ledger.Snapshot, request reports.DossierRequest) (*reports.HandoffCitation, error) {
	if request.HandoffID == "" {
		return nil, nil
	}
	citations, err := a.handoffs.Cite(snapshot, request.HandoffID, request.Case.Context, request.Roots)
	if err != nil {
		return nil, err
	}
	links := make([]reports.HandoffLink, 0, len(citations.Chain))
	for _, record := range citations.Chain {
		links = append(links, reports.HandoffLink{
			ID: record.ID, FromScope: record.FromScope, ToScope: record.ToScope,
			TransferredOn: record.TransferredOn, Mode: record.Mode,
			AcceptedOn: record.AcceptedOn, AcceptedScope: record.AcceptedScope,
		})
	}
	return &reports.HandoffCitation{
		ID: citations.Handoff.ID, CaseID: citations.Handoff.CaseID,
		FromScope: citations.Handoff.FromScope, ToScope: citations.Handoff.ToScope,
		TransferredOn: citations.Handoff.TransferredOn, Mode: citations.Handoff.Mode,
		AcceptedOn: citations.Handoff.AcceptedOn, AcceptedScope: citations.Handoff.AcceptedScope,
		Chain: links, ClauseGazettes: citations.ClauseGazettes,
	}, nil
}
