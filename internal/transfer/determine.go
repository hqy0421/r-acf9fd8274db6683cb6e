package transfer

import (
	"slices"

	"clausechronicle/internal/ledger"
	"clausechronicle/internal/model"
	"clausechronicle/internal/reports"
	"clausechronicle/internal/resolve"
)

// TransitionStep cites one destination gazette whose transition rule governs
// the handoff: retained means it keeps the predecessor in force.
type TransitionStep struct {
	Notice   string           `json:"notice"`
	Sequence uint64           `json:"sequence"`
	Version  string           `json:"version"`
	Scope    string           `json:"scope"`
	Retained bool             `json:"retained"`
	Reason   string           `json:"reason"`
	Source   resolve.Evidence `json:"source"`
}

type ClauseDetermination struct {
	Clause               string           `json:"clause"`
	Decision             string           `json:"decision"`
	Result               resolve.Result   `json:"result"`
	Governing            *TransitionStep  `json:"governing,omitempty"`
	TransitionProvenance []TransitionStep `json:"transition_provenance,omitempty"`
}

type DeterminationRequest struct {
	HandoffID string            `json:"handoff_id"`
	Context   model.CaseContext `json:"context"`
	Clauses   []string          `json:"clauses"`
	Sequence  *uint64           `json:"sequence,omitempty"`
}

type Determination struct {
	Sequence uint64                `json:"sequence"`
	Handoff  HandoffRecord         `json:"handoff"`
	Context  model.CaseContext     `json:"context"`
	Clauses  []ClauseDetermination `json:"clauses"`
}

const (
	decisionRetained       = "retained"
	decisionExcluded       = "external-filing-excluded"
	decisionOrdinary       = "ordinary"
	decisionUnavailable    = "unavailable"
	reasonAfterCutoff      = "filed-on-or-after-cutoff"
	reasonRetentionEnded   = "retention-window-ended"
	reasonExternalExcluded = "external-filing-excluded"
	reasonRetained         = "predecessor-retained"
)

// destinationContext applies the handoff's statutory acceptance facts to a
// case context at the destination jurisdiction.
func destinationContext(record HandoffRecord, base model.CaseContext) model.CaseContext {
	return model.CaseContext{
		Scope:      record.ToScope,
		On:         base.On,
		Known:      base.Known,
		Filed:      record.AcceptedOn,
		FiledScope: record.AcceptedScope,
	}
}

// transitionProvenance evaluates every visible transition version in the
// destination lineage for the clause and reports the gazette each rule cites.
func transitionProvenance(snapshot ledger.Snapshot, q model.Query) []TransitionStep {
	lineage := model.Lineage(q.Scope)
	steps := []TransitionStep{}
	for _, entry := range snapshot.Entries {
		if entry.Notice.Published > q.Known {
			continue
		}
		for _, version := range entry.Notice.Versions {
			rule := version.Transition
			if version.Clause != q.Clause || rule == nil ||
				!slices.Contains(lineage, version.Scope) || version.TakesEffect > q.On {
				continue
			}
			evidence := resolve.Evidence{Notice: entry.Notice.ID, Published: entry.Notice.Published, Sequence: entry.Sequence}
			switch {
			case resolve.TransitionApplies(rule, q):
				steps = append(steps, TransitionStep{
					Notice: entry.Notice.ID, Sequence: entry.Sequence, Version: version.ID, Scope: version.Scope,
					Retained: true, Reason: reasonRetained, Source: evidence,
				})
			case rule.ExcludeExternalFiled && q.FiledScope != "" && q.FiledScope != q.Scope &&
				q.Filed < rule.FiledBefore && q.On < rule.RetainUntil:
				steps = append(steps, TransitionStep{
					Notice: entry.Notice.ID, Sequence: entry.Sequence, Version: version.ID, Scope: version.Scope,
					Retained: false, Reason: reasonExternalExcluded, Source: evidence,
				})
			default:
				reason := reasonAfterCutoff
				if q.On >= rule.RetainUntil {
					reason = reasonRetentionEnded
				}
				steps = append(steps, TransitionStep{
					Notice: entry.Notice.ID, Sequence: entry.Sequence, Version: version.ID, Scope: version.Scope,
					Retained: false, Reason: reason, Source: evidence,
				})
			}
		}
	}
	slices.SortFunc(steps, func(a, b TransitionStep) int {
		if a.Sequence < b.Sequence {
			return -1
		}
		if a.Sequence > b.Sequence {
			return 1
		}
		if a.Version < b.Version {
			return -1
		}
		return 1
	})
	return steps
}

func governingStep(result resolve.Result, steps []TransitionStep) *TransitionStep {
	var retained, excluded, other *TransitionStep
	for i := range steps {
		step := &steps[i]
		switch {
		case step.Retained:
			// Prefer the rule that actually retains the selected predecessor.
			if retained == nil || slices.Contains(result.RetainedAgainst, step.Version) {
				retained = step
			}
		case step.Reason == reasonExternalExcluded:
			if excluded == nil {
				excluded = step
			}
		default:
			if other == nil {
				other = step
			}
		}
	}
	switch {
	case retained != nil:
		return retained
	case excluded != nil:
		return excluded
	default:
		return other
	}
}

func clauseDecision(result resolve.Result, steps []TransitionStep) string {
	step := governingStep(result, steps)
	switch {
	case step == nil:
		if !result.Found {
			return decisionUnavailable
		}
		return decisionOrdinary
	case step.Retained:
		return decisionRetained
	case step.Reason == reasonExternalExcluded:
		return decisionExcluded
	default:
		return decisionOrdinary
	}
}

// Determine re-resolves every requested clause under the destination
// transition rules using the handoff's statutory acceptance date.
func (s Service) Determine(snapshot ledger.Snapshot, request DeterminationRequest) (Determination, error) {
	record, ok := s.Record(request.HandoffID)
	if !ok {
		return Determination{}, model.Invalid("unknown handoff %q", request.HandoffID)
	}
	if err := model.ValidateKeys(request.Clauses, 50, "handoff clauses"); err != nil {
		return Determination{}, err
	}
	if request.Sequence != nil {
		var err error
		snapshot, err = snapshot.Prefix(*request.Sequence)
		if err != nil {
			return Determination{}, err
		}
	}
	context := destinationContext(record, request.Context)
	if err := context.Validate(); err != nil {
		return Determination{}, err
	}
	out := Determination{
		Sequence: snapshot.Sequence, Handoff: record, Context: context,
		Clauses: make([]ClauseDetermination, 0, len(request.Clauses)),
	}
	for _, clause := range request.Clauses {
		query := context.Query(clause)
		result, err := resolve.Find(snapshot, query)
		if err != nil {
			return Determination{}, err
		}
		steps := transitionProvenance(snapshot, query)
		out.Clauses = append(out.Clauses, ClauseDetermination{
			Clause: clause, Decision: clauseDecision(result, steps),
			Result: result, Governing: governingStep(result, steps), TransitionProvenance: steps,
		})
	}
	return out, nil
}

// TransferComparison resolves the same clause at origin and destination using
// one shared handoff fact, and points at the gazette that governs each side.
type TransferComparison struct {
	Handoff            HandoffRecord     `json:"handoff"`
	Clause             string            `json:"clause"`
	Origin             resolve.Result    `json:"origin"`
	Destination        resolve.Result    `json:"destination"`
	Changes            []string          `json:"changes"`
	OriginGazette      *resolve.Evidence `json:"origin_gazette,omitempty"`
	DestinationGazette *resolve.Evidence `json:"destination_gazette,omitempty"`
}

func (s Service) Compare(snapshot ledger.Snapshot, handoffID, clause string, base model.CaseContext) (TransferComparison, error) {
	if !model.Key(clause) {
		return TransferComparison{}, model.Invalid("invalid clause key")
	}
	record, ok := s.Record(handoffID)
	if !ok {
		return TransferComparison{}, model.Invalid("unknown handoff %q", handoffID)
	}
	origin := base
	origin.Scope = record.FromScope
	origin.Filed = record.AcceptedOn
	origin.FiledScope = record.AcceptedScope
	destination := destinationContext(record, base)
	if err := origin.Validate(); err != nil {
		return TransferComparison{}, err
	}
	if err := destination.Validate(); err != nil {
		return TransferComparison{}, err
	}
	left, err := resolve.Find(snapshot, origin.Query(clause))
	if err != nil {
		return TransferComparison{}, err
	}
	right, err := resolve.Find(snapshot, destination.Query(clause))
	if err != nil {
		return TransferComparison{}, err
	}
	comparison := reports.CompareResults(snapshot.Sequence, left, right)
	out := TransferComparison{
		Handoff: record, Clause: clause, Origin: left, Destination: right, Changes: comparison.Changes,
	}
	if left.Source != nil {
		out.OriginGazette = left.Source
	}
	steps := transitionProvenance(snapshot, destination.Query(clause))
	if governing := governingStep(right, steps); governing != nil {
		out.DestinationGazette = &governing.Source
	} else if right.Source != nil {
		out.DestinationGazette = right.Source
	}
	return out, nil
}

// Citations is the transfer evidence embedded in a case dossier: the full
// handoff chain plus the destination gazette that each clause decision cites.
type Citations struct {
	Handoff        HandoffRecord     `json:"handoff"`
	Chain          []HandoffRecord   `json:"chain"`
	ClauseGazettes map[string]string `json:"clause_gazettes,omitempty"`
}

func (s Service) Cite(snapshot ledger.Snapshot, handoffID string, base model.CaseContext, clauses []string) (Citations, error) {
	record, ok := s.Record(handoffID)
	if !ok {
		return Citations{}, model.Invalid("unknown handoff %q", handoffID)
	}
	chain, err := s.Chain(record.CaseID)
	if err != nil {
		return Citations{}, err
	}
	context := destinationContext(record, base)
	out := Citations{Handoff: record, Chain: chain, ClauseGazettes: map[string]string{}}
	for _, clause := range clauses {
		query := context.Query(clause)
		result, err := resolve.Find(snapshot, query)
		if err != nil {
			return Citations{}, err
		}
		if governing := governingStep(result, transitionProvenance(snapshot, query)); governing != nil {
			out.ClauseGazettes[clause] = governing.Notice
		} else if result.Source != nil {
			out.ClauseGazettes[clause] = result.Source.Notice
		}
	}
	return out, nil
}
