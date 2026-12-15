package scanapi

import (
	"net/http"
	"slices"
	"strings"

	"cafe-persistence/internal/domain"
	"cafe-persistence/internal/enrichmenttransition"
	"cafe-persistence/internal/wallettransition"

	"github.com/google/uuid"
)

type enrichmentTransitionBody struct {
	TransitionID string                                           `json:"transition_id"`
	UserID       string                                           `json:"user_id"`
	Family       string                                           `json:"family"`
	SourceStates []string                                         `json:"source_states"`
	TargetState  string                                           `json:"target_state"`
	QuotaAction  string                                           `json:"quota_action"`
	Result       *enrichmenttransition.EnrichmentTransitionResult `json:"result,omitempty"`
	Error        *string                                          `json:"error,omitempty"`
}

type enrichmentTransitionResponse struct {
	Outcome string  `json:"outcome"`
	Status  *string `json:"status,omitempty"`
}

// ApplyEnrichmentTransition serves POST /internal/scan/v1/wallets/scans/{scan_id}/enrichments/{enrichment_id}/transition
// (technical design §5.8). Protocol errors are 400; every other answer is 200 with an outcome.
func (h *Handler) ApplyEnrichmentTransition(w http.ResponseWriter, r *http.Request) {
	headerUser, ok := h.requireUserID(w, r)
	if !ok {
		return
	}
	scanID, err := parseScanIDPath(r)
	if err != nil {
		writeBadRequest(w, r, err.Error())
		return
	}
	enrichmentID, err := uuid.Parse(strings.TrimSpace(r.PathValue("enrichment_id")))
	if err != nil {
		writeBadRequest(w, r, "enrichment_id must be a UUID")
		return
	}
	var body enrichmentTransitionBody
	if err := decodeJSON(r, &body); err != nil {
		writeBadRequest(w, r, "invalid request body")
		return
	}
	cmd, valid := enrichmentCommand(headerUser, &body)
	if !valid {
		writeJSON(w, http.StatusOK, enrichmentTransitionResponse{Outcome: wallettransition.OutcomeRejected})
		return
	}
	res := enrichmenttransition.Apply(h.walletDB, h.ledger, scanID, enrichmentID, cmd)
	writeJSON(w, http.StatusOK, enrichmentTransitionResponse{Outcome: res.Outcome, Status: res.Status})
}

// enrichmentCommand validates the field rules of design §5.8. A false result is a rejection with no write.
func enrichmentCommand(headerUser uuid.UUID, body *enrichmentTransitionBody) (enrichmenttransition.Command, bool) {
	userID, err := uuid.Parse(strings.TrimSpace(body.UserID))
	if err != nil || userID != headerUser {
		return enrichmenttransition.Command{}, false
	}
	if strings.TrimSpace(body.TransitionID) == "" || body.Family != domain.EnrichmentFamilyHistory ||
		!quotaMatches(body.Family, body.TargetState, body.QuotaAction) || !sourcesValid(body.TargetState, body.SourceStates) {
		return enrichmenttransition.Command{}, false
	}
	errText, ok := errorAndResultValid(body)
	if !ok {
		return enrichmenttransition.Command{}, false
	}
	return enrichmenttransition.Command{
		TransitionID: strings.TrimSpace(body.TransitionID),
		UserID:       userID,
		Family:       body.Family,
		SourceStates: body.SourceStates,
		TargetState:  body.TargetState,
		QuotaAction:  body.QuotaAction,
		Result:       body.Result,
		Error:        errText,
	}, true
}

// quotaMatches applies the pairing of design §5.21 rule 3: history moves no credit, and a deployer enrichment keeps its
// credit on DONE and releases it on ERROR. Any other quota_action is a rejection.
func quotaMatches(family, target, action string) bool {
	want, ok := quotaForEnrichment(family, target)
	return ok && action == want
}

// quotaForEnrichment returns the quota_action that the family and the target state pair with.
func quotaForEnrichment(family, target string) (string, bool) {
	switch family {
	case domain.EnrichmentFamilyHistory:
		return wallettransition.QuotaNone, true
	case domain.EnrichmentFamilyDeployer:
		switch target {
		case domain.EnrichmentStatusPending, domain.EnrichmentStatusRunning:
			return wallettransition.QuotaNone, true
		case domain.EnrichmentStatusDone:
			return wallettransition.QuotaKeep, true
		case domain.EnrichmentStatusError:
			return wallettransition.QuotaRelease, true
		}
	}
	return "", false
}

// sourcesValid applies the source_states rule of the target (design §5.8): DONE and ERROR are never a source.
func sourcesValid(target string, sources []string) bool {
	switch target {
	case domain.EnrichmentStatusPending, domain.EnrichmentStatusRunning:
		return slices.Equal(sources, []string{domain.EnrichmentStatusPending})
	case domain.EnrichmentStatusDone, domain.EnrichmentStatusError:
		seen := make(map[string]bool, 2)
		for _, s := range sources {
			if (s != domain.EnrichmentStatusPending && s != domain.EnrichmentStatusRunning) || seen[s] {
				return false
			}
			seen[s] = true
		}
		return len(sources) > 0
	default:
		return false
	}
}

// errorAndResultValid applies the error and result presence rules of the target once, and returns the trimmed
// error text (design §5.8): ERROR requires a non-empty error and takes an optional result, RUNNING takes neither,
// PENDING and DONE require a result and no error.
func errorAndResultValid(body *enrichmentTransitionBody) (string, bool) {
	r := body.Result
	switch body.TargetState {
	case domain.EnrichmentStatusRunning:
		return "", body.Error == nil && r == nil
	case domain.EnrichmentStatusError:
		if body.Error == nil {
			return "", false
		}
		text := strings.TrimSpace(*body.Error)
		return text, text != "" && (r == nil || chainsValid(body.TargetState, r))
	default:
		return "", body.Error == nil && r != nil && chainsValid(body.TargetState, r)
	}
}

// chainsValid applies the chain rules and the address-level rules for a target that carries a result.
func chainsValid(target string, r *enrichmenttransition.EnrichmentTransitionResult) bool {
	if len(r.Chains) == 0 || len(r.RelatedAddresses) != 0 {
		return false
	}
	if target == domain.EnrichmentStatusDone {
		if !recoveryValid(r) {
			return false
		}
	} else if r.PublicKey != "" || r.TransactionHash != "" || r.ExposedNetwork != "" || r.PublicKeyRecovery != "" {
		return false
	}
	seen := make(map[int64]bool, len(r.Chains))
	pending := false
	for _, c := range r.Chains {
		if c.ChainID <= 0 || seen[c.ChainID] || c.Deployer != "" || c.CreationTxHash != "" {
			return false
		}
		seen[c.ChainID] = true
		if !chainOutcomeAllowed(target, c.Outcome) || (c.Code != "") != (c.Outcome == domain.EnrichmentOutcomeError) ||
			(c.TransactionHash != "") != (c.Outcome == domain.EnrichmentOutcomeObserved) {
			return false
		}
		pending = pending || c.Outcome == domain.EnrichmentOutcomePending
	}
	return pending || target != domain.EnrichmentStatusPending
}

func chainOutcomeAllowed(target, outcome string) bool {
	switch outcome {
	case domain.EnrichmentOutcomeError:
		return true
	case domain.EnrichmentOutcomePending:
		return target == domain.EnrichmentStatusPending
	case domain.EnrichmentOutcomeObserved:
		return target == domain.EnrichmentStatusDone
	case domain.EnrichmentOutcomeNotObserved:
		return target != domain.EnrichmentStatusError
	default:
		return false
	}
}

// recoveryValid applies the DONE address-level rules: recovered or unresolved, never not_required.
func recoveryValid(r *enrichmenttransition.EnrichmentTransitionResult) bool {
	set := r.PublicKey != "" && r.TransactionHash != "" && r.ExposedNetwork != ""
	none := r.PublicKey == "" && r.TransactionHash == "" && r.ExposedNetwork == ""
	switch domain.PublicKeyRecovery(r.PublicKeyRecovery) {
	case domain.PublicKeyRecoveryRecovered:
		return set
	case domain.PublicKeyRecoveryUnresolved:
		return none
	default:
		return false
	}
}
