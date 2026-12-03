package httpapi_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"clausechronicle/internal/model"
	"clausechronicle/internal/reports"
	"clausechronicle/internal/resolve"
	"clausechronicle/internal/transfer"
)

func handoffNotices(t *testing.T) []model.Notice {
	t.Helper()
	out := fixture(t)
	data, err := os.ReadFile("../../fixtures/handoffs.json")
	if err != nil {
		t.Fatal(err)
	}
	var notices []model.Notice
	if err := json.Unmarshal(data, &notices); err != nil {
		t.Fatal(err)
	}
	return append(out, notices...)
}

func publishAll(t *testing.T, h http.Handler, notices []model.Notice) {
	t.Helper()
	for _, n := range notices {
		send(t, h, http.MethodPost, "/v1/notices", n, http.StatusCreated, nil)
	}
}

func certificateHandoff() transfer.HandoffInput {
	return transfer.HandoffInput{
		ID: "hf-0001", CaseID: "case-alpha", FromScope: "inner-bay", ToScope: "harbor",
		TransferredOn: "2025-04-10", Mode: transfer.ModeCertificate,
		OriginalAcceptedOn: "2025-03-05", OriginalAcceptedScope: "inner-bay",
		Certificate: "cert-alpha-1", Note: "Inner Bay transfer with certificate",
	}
}

func reopenedHandoff() transfer.HandoffInput {
	return transfer.HandoffInput{
		ID: "hf-0002", CaseID: "case-beta", FromScope: "inner-bay", ToScope: "harbor",
		TransferredOn: "2025-04-10", Mode: transfer.ModeReopen, ReopenedOn: "2025-04-10",
	}
}

func determination(t *testing.T, h http.Handler, handoffID string) transfer.Determination {
	t.Helper()
	request := transfer.DeterminationRequest{
		HandoffID: handoffID,
		Context:   model.CaseContext{On: "2025-05-10", Known: "2025-05-12"},
		Clauses:   []string{"waterway-notice", "berth-permit"},
	}
	var out transfer.Determination
	send(t, h, http.MethodPost, "/v1/transfer-determinations", request, http.StatusOK, &out)
	return out
}

func TestHandoffDeterminationsRetainOrExcludeByGazette(t *testing.T) {
	h := server(t, "")
	publishAll(t, h, handoffNotices(t))

	var receipt transfer.Receipt
	send(t, h, http.MethodPost, "/v1/handoffs", certificateHandoff(), http.StatusCreated, &receipt)
	if receipt.Sequence != 1 || receipt.Replay {
		t.Fatalf("unexpected receipt: %+v", receipt)
	}
	send(t, h, http.MethodPost, "/v1/handoffs", certificateHandoff(), http.StatusOK, &receipt)
	if !receipt.Replay {
		t.Fatal("identical handoff should replay")
	}
	conflict := certificateHandoff()
	conflict.Note = "changed"
	send(t, h, http.MethodPost, "/v1/handoffs", conflict, http.StatusBadRequest, nil)
	send(t, h, http.MethodPost, "/v1/handoffs", reopenedHandoff(), http.StatusCreated, nil)

	cert := determination(t, h, "hf-0001")
	if cert.Context.Scope != "harbor" || cert.Context.Filed != "2025-03-05" || cert.Context.FiledScope != "inner-bay" {
		t.Fatalf("certificate acceptance facts not preserved: %+v", cert.Context)
	}
	waterway := cert.Clauses[0]
	if waterway.Clause != "waterway-notice" || waterway.Decision != "retained" ||
		waterway.Result.Version != "water-1" || waterway.Governing == nil ||
		!waterway.Governing.Retained || waterway.Governing.Notice != "harbor-gazette-008" {
		t.Fatalf("certificate waterway should keep the predecessor via harbor-gazette-008: %+v", waterway)
	}
	berth := cert.Clauses[1]
	if berth.Clause != "berth-permit" || berth.Decision != "external-filing-excluded" ||
		berth.Result.Version != "permit-2" || berth.Governing == nil || berth.Governing.Retained ||
		berth.Governing.Notice != "harbor-gazette-010" || berth.Governing.Reason != "external-filing-excluded" {
		t.Fatalf("external acceptance must be excluded even with an early original date: %+v", berth)
	}

	reopened := determination(t, h, "hf-0002")
	if reopened.Context.Filed != "2025-04-10" || reopened.Context.FiledScope != "harbor" {
		t.Fatalf("reopening should restart acceptance at the destination: %+v", reopened.Context)
	}
	if row := reopened.Clauses[0]; row.Decision != "ordinary" || row.Result.Version != "water-2" {
		t.Fatalf("reopened date misses the waterway cutoff, ordinary rule expected: %+v", row)
	}
	if row := reopened.Clauses[1]; row.Decision != "retained" || row.Result.Version != "permit-1" {
		t.Fatalf("local reopening before the berth cutoff should retain the predecessor: %+v", row)
	}
}

func TestApplicableHonorsFiledScopeAndKeepsDateOnlyBackwardCompatibility(t *testing.T) {
	h := server(t, "")
	publishAll(t, h, handoffNotices(t))
	base := "clause=berth-permit&scope=harbor&on=2025-05-10&known=2025-05-12&filed=2025-03-05"
	var external struct {
		Result resolve.Result
	}
	send(t, h, http.MethodGet, "/v1/applicable?"+base+"&filed_scope=inner-bay", nil, http.StatusOK, &external)
	if external.Result.Version != "permit-2" {
		t.Fatalf("external filing must be excluded: %+v", external.Result)
	}
	send(t, h, http.MethodGet, "/v1/applicable?"+base+"&filed_scope=harbor", nil, http.StatusOK, &external)
	if external.Result.Version != "permit-1" {
		t.Fatalf("local filing keeps the predecessor: %+v", external.Result)
	}
	send(t, h, http.MethodGet, "/v1/applicable?"+base, nil, http.StatusOK, &external)
	if external.Result.Version != "permit-1" {
		t.Fatalf("queries without acceptance jurisdiction keep the date-only rule: %+v", external.Result)
	}
	send(t, h, http.MethodGet,
		"/v1/applicable?clause=berth-permit&scope=harbor&on=2025-05-10&known=2025-05-12&filed_scope=harbor",
		nil, http.StatusBadRequest, nil)
}

func TestHandoffChainRecordsEveryJurisdictionTransfer(t *testing.T) {
	h := server(t, "")
	first := transfer.HandoffInput{
		ID: "hf-1001", CaseID: "case-gamma", FromScope: "union", ToScope: "harbor",
		TransferredOn: "2025-03-01", Mode: transfer.ModeCertificate,
		OriginalAcceptedOn: "2025-02-10", OriginalAcceptedScope: "union",
	}
	second := transfer.HandoffInput{
		ID: "hf-1002", CaseID: "case-gamma", FromScope: "harbor", ToScope: "union",
		TransferredOn: "2025-04-05", Mode: transfer.ModeReopen, ReopenedOn: "2025-04-05",
	}
	send(t, h, http.MethodPost, "/v1/handoffs", first, http.StatusCreated, nil)

	broken := second
	broken.FromScope = "inner-bay"
	send(t, h, http.MethodPost, "/v1/handoffs", broken, http.StatusBadRequest, nil)
	predated := second
	predated.TransferredOn = "2025-02-20"
	send(t, h, http.MethodPost, "/v1/handoffs", predated, http.StatusBadRequest, nil)

	send(t, h, http.MethodPost, "/v1/handoffs", second, http.StatusCreated, nil)
	var chain struct {
		CaseID   string                   `json:"case_id"`
		Handoffs []transfer.HandoffRecord `json:"handoffs"`
	}
	send(t, h, http.MethodGet, "/v1/cases/case-gamma/handoffs", nil, http.StatusOK, &chain)
	if chain.CaseID != "case-gamma" || len(chain.Handoffs) != 2 ||
		chain.Handoffs[0].ID != "hf-1001" || chain.Handoffs[1].AcceptedScope != "union" {
		t.Fatalf("wrong handoff chain: %+v", chain)
	}
}

func TestHandoffBatchIsIdempotentAndDossierCitesSameFact(t *testing.T) {
	h := server(t, "")
	publishAll(t, h, handoffNotices(t))
	send(t, h, http.MethodPost, "/v1/handoffs", certificateHandoff(), http.StatusCreated, nil)

	first := transfer.HandoffInput{
		ID: "hf-2001", CaseID: "case-batch-1", FromScope: "inner-bay", ToScope: "harbor",
		TransferredOn: "2025-04-10", Mode: transfer.ModeReopen, ReopenedOn: "2025-04-10",
	}
	second := transfer.HandoffInput{
		ID: "hf-2002", CaseID: "case-batch-2", FromScope: "inner-bay", ToScope: "harbor",
		TransferredOn: "2025-04-10", Mode: transfer.ModeReopen, ReopenedOn: "2025-04-10",
	}
	var batch transfer.BatchResult
	send(t, h, http.MethodPost, "/v1/handoffs/batch",
		map[string]any{"handoffs": []transfer.HandoffInput{first, second}}, http.StatusOK, &batch)
	if batch.Accepted != 2 || batch.Replayed != 0 || len(batch.Receipts) != 2 {
		t.Fatalf("wrong batch result: %+v", batch)
	}
	send(t, h, http.MethodPost, "/v1/handoffs/batch",
		map[string]any{"handoffs": []transfer.HandoffInput{first, second}}, http.StatusOK, &batch)
	if batch.Accepted != 0 || batch.Replayed != 2 {
		t.Fatalf("batch replay not idempotent: %+v", batch)
	}
	invalid := first
	invalid.Mode = "sideways"
	send(t, h, http.MethodPost, "/v1/handoffs/batch",
		map[string]any{"handoffs": []transfer.HandoffInput{invalid}}, http.StatusBadRequest, nil)

	destinationContext := model.CaseContext{
		Scope: "harbor", On: "2025-05-10", Known: "2025-05-12",
		Filed: "2025-03-05", FiledScope: "inner-bay",
	}
	dossierRequest := reports.DossierRequest{
		Case:      model.NamedCase{ID: "case-alpha", Label: "Transferred case", Context: destinationContext},
		Roots:     []string{"waterway-notice", "berth-permit"},
		Trace:     true,
		HandoffID: "hf-0001",
	}
	var dossier reports.Dossier
	send(t, h, http.MethodPost, "/v1/dossiers", dossierRequest, http.StatusOK, &dossier)
	if dossier.Handoff == nil || dossier.Handoff.ID != "hf-0001" || len(dossier.Handoff.Chain) != 1 {
		t.Fatalf("dossier missing handoff citation: %+v", dossier.Handoff)
	}
	if dossier.Handoff.ClauseGazettes["waterway-notice"] != "harbor-gazette-008" ||
		dossier.Handoff.ClauseGazettes["berth-permit"] != "harbor-gazette-010" {
		t.Fatalf("dossier must name the retaining and the excluding gazette: %+v", dossier.Handoff.ClauseGazettes)
	}
	noticeIDs := make([]string, 0, len(dossier.Notices))
	for _, n := range dossier.Notices {
		noticeIDs = append(noticeIDs, n.ID)
	}
	if !slices.Contains(noticeIDs, "harbor-gazette-008") {
		t.Fatalf("retaining gazette absent from dossier sources: %v", noticeIDs)
	}

	markup := export(t, h, "/v1/dossiers/markdown", dossierRequest)
	if !strings.Contains(markup.Body.String(), "Transfer handoff hf-0001") ||
		!strings.Contains(markup.Body.String(), "harbor-gazette-010") ||
		!strings.Contains(markup.Body.String(), "Governing gazettes") {
		t.Fatalf("markdown lacks transfer evidence: %s", markup.Body)
	}

	dossierRequest.HandoffID = ""
	var plain reports.Dossier
	send(t, h, http.MethodPost, "/v1/dossiers", dossierRequest, http.StatusOK, &plain)
	if plain.Handoff != nil {
		t.Fatalf("dossier without a handoff must stay backward compatible: %+v", plain.Handoff)
	}
}

func TestTransferComparisonCitesTheGoverningGazettes(t *testing.T) {
	h := server(t, "")
	publishAll(t, h, handoffNotices(t))
	uplandHandoff := transfer.HandoffInput{
		ID: "hf-3001", CaseID: "case-delta", FromScope: "upland", ToScope: "harbor",
		TransferredOn: "2025-04-10", Mode: transfer.ModeCertificate,
		OriginalAcceptedOn: "2025-03-05", OriginalAcceptedScope: "upland",
	}
	send(t, h, http.MethodPost, "/v1/handoffs", uplandHandoff, http.StatusCreated, nil)
	request := map[string]any{
		"handoff_id": "hf-3001",
		"clause":     "berth-permit",
		"context":    model.CaseContext{On: "2025-05-10", Known: "2025-05-12"},
	}
	var comparison transfer.TransferComparison
	send(t, h, http.MethodPost, "/v1/transfer-comparisons", request, http.StatusOK, &comparison)
	if comparison.Origin.Version != "permit-1" || comparison.Destination.Version != "permit-2" {
		t.Fatalf("origin and destination should resolve different versions: %+v", comparison)
	}
	if comparison.OriginGazette == nil || comparison.OriginGazette.Notice != "union-gazette-002" ||
		comparison.DestinationGazette == nil || comparison.DestinationGazette.Notice != "harbor-gazette-010" ||
		!slices.Contains(comparison.Changes, "version") {
		t.Fatalf("comparison must cite both gazettes on one handoff fact: %+v", comparison)
	}
	request["handoff_id"] = "hf-missing"
	send(t, h, http.MethodPost, "/v1/transfer-comparisons", request, http.StatusBadRequest, nil)
}

func TestHandoffLedgerSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	h := server(t, path)
	send(t, h, http.MethodPost, "/v1/handoffs", certificateHandoff(), http.StatusCreated, nil)

	restarted := server(t, path)
	var chain struct {
		Handoffs []transfer.HandoffRecord `json:"handoffs"`
	}
	send(t, restarted, http.MethodGet, "/v1/cases/case-alpha/handoffs", nil, http.StatusOK, &chain)
	if len(chain.Handoffs) != 1 || chain.Handoffs[0].AcceptedOn != "2025-03-05" {
		t.Fatalf("handoff ledger did not survive restart: %+v", chain)
	}
}

func TestExplainAndDeterminationSurfaceExclusionAndSequencePin(t *testing.T) {
	h := server(t, "")
	notices := handoffNotices(t)
	publishAll(t, h, notices)
	send(t, h, http.MethodPost, "/v1/handoffs", certificateHandoff(), http.StatusCreated, nil)

	// The ordinary waterway transition still keeps the predecessor for an outside filing.
	excludedQuery := model.Query{
		Clause: "waterway-notice", Scope: "harbor", On: "2025-05-10", Known: "2025-05-12",
		Filed: "2025-03-05", FiledScope: "inner-bay",
	}
	var explanation resolve.Explanation
	send(t, h, http.MethodPost, "/v1/explain", map[string]any{"query": excludedQuery}, http.StatusOK, &explanation)
	found := false
	for _, version := range explanation.Versions {
		if version.Version == "water-2" && version.Decision == "transition-keeps-predecessor" {
			found = true
		}
	}
	if !found {
		t.Fatalf("water-2 should retain the predecessor for an external filing under the ordinary rule: %+v", explanation.Versions)
	}

	// The berth gazette expressly rejects acceptance outside its jurisdiction.
	excludedQuery.Clause = "berth-permit"
	send(t, h, http.MethodPost, "/v1/explain", map[string]any{"query": excludedQuery}, http.StatusOK, &explanation)
	found = false
	for _, version := range explanation.Versions {
		if version.Version == "permit-2" && version.Decision == "external-filing-excluded" {
			found = true
		}
	}
	if !found {
		t.Fatalf("permit-2 must be flagged as excluding external filings: %+v", explanation.Versions)
	}

	// At the prefix before the berth clause was published (sequence 3), no text applies.
	pinned := transfer.DeterminationRequest{
		HandoffID: "hf-0001",
		Context:   model.CaseContext{On: "2025-05-10", Known: "2025-05-12"},
		Clauses:   []string{"berth-permit"},
	}
	seq := uint64(3)
	pinned.Sequence = &seq
	var determination transfer.Determination
	send(t, h, http.MethodPost, "/v1/transfer-determinations", pinned, http.StatusOK, &determination)
	if determination.Sequence != 3 || determination.Clauses[0].Decision != "unavailable" {
		t.Fatalf("pinned prefix must not see the later berth gazette: %+v", determination)
	}
	// At sequence 4 the union text exists but no destination transition governs it yet.
	seq = 4
	send(t, h, http.MethodPost, "/v1/transfer-determinations", pinned, http.StatusOK, &determination)
	if determination.Clauses[0].Decision != "ordinary" || determination.Clauses[0].Governing != nil {
		t.Fatalf("prefix 4 should apply the ordinary union text without a governing transition: %+v", determination.Clauses[0])
	}
	pinned.Sequence = nil
	send(t, h, http.MethodPost, "/v1/transfer-determinations", pinned, http.StatusOK, &determination)
	if determination.Clauses[0].Decision != "external-filing-excluded" {
		t.Fatalf("full ledger should exclude the external filing: %+v", determination.Clauses[0])
	}

	send(t, h, http.MethodPost, "/v1/transfer-determinations",
		transfer.DeterminationRequest{HandoffID: "hf-unknown", Context: pinned.Context, Clauses: []string{"berth-permit"}},
		http.StatusBadRequest, nil)
}

func TestHandoffValidationRejectsBrokenInputs(t *testing.T) {
	h := server(t, "")
	valid := certificateHandoff()

	sameScope := valid
	sameScope.ID = "hf-bad-1"
	sameScope.ToScope = "inner-bay"
	send(t, h, http.MethodPost, "/v1/handoffs", sameScope, http.StatusBadRequest, nil)

	missingAcceptance := valid
	missingAcceptance.ID = "hf-bad-2"
	missingAcceptance.OriginalAcceptedOn = ""
	send(t, h, http.MethodPost, "/v1/handoffs", missingAcceptance, http.StatusBadRequest, nil)

	reopenWithOriginal := reopenedHandoff()
	reopenWithOriginal.ID = "hf-bad-3"
	reopenWithOriginal.OriginalAcceptedOn = "2025-03-01"
	reopenWithOriginal.OriginalAcceptedScope = "inner-bay"
	send(t, h, http.MethodPost, "/v1/handoffs", reopenWithOriginal, http.StatusBadRequest, nil)

	lateAcceptance := valid
	lateAcceptance.ID = "hf-bad-4"
	lateAcceptance.OriginalAcceptedOn = "2025-04-20"
	send(t, h, http.MethodPost, "/v1/handoffs", lateAcceptance, http.StatusBadRequest, nil)

	send(t, h, http.MethodPost, "/v1/handoffs", valid, http.StatusCreated, nil)
}
