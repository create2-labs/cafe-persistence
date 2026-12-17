package scanapi

import (
	"net/http"
	"slices"
	"strings"

	"cafe-persistence/internal/domain"
	"cafe-persistence/internal/enrichmenttransition"
	"cafe-persistence/internal/wallettransition"

	"github.com/create2-labs/cafe-contracts/address"
	addressv1 "github.com/create2-labs/cafe-contracts/observation/address/v1"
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
	if strings.TrimSpace(body.TransitionID) == "" || !enrichmentFamilyAccepted(body.Family) ||
		!quotaMatches(body.Family, body.TargetState, body.QuotaAction) || !sourcesValid(body.TargetState, body.SourceStates) {
		return enrichmenttransition.Command{}, false
	}
	errText, ok := errorAndResultValid(body)
	if !ok {
		return enrichmenttransition.Command{}, false
	}
	if body.Family == domain.EnrichmentFamilyDeployer && body.Result != nil {
		result := *body.Result
		result.Chains = normalizeDeployerChains(result.Chains)
		body.Result = &result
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

// enrichmentFamilyAccepted reports the families of design §5.22 rule 1: history and deployer.
func enrichmentFamilyAccepted(family string) bool {
	return family == domain.EnrichmentFamilyHistory || family == domain.EnrichmentFamilyDeployer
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
		return text, text != "" && (r == nil || chainsValid(body.Family, body.TargetState, r))
	default:
		return "", body.Error == nil && r != nil && chainsValid(body.Family, body.TargetState, r)
	}
}

// chainsValid applies the chain rules and the address-level rules of the family for a target that carries a result.
func chainsValid(family, target string, r *enrichmenttransition.EnrichmentTransitionResult) bool {
	if len(r.Chains) == 0 || !addressLevelValid(family, target, r) {
		return false
	}
	seen := make(map[int64]bool, len(r.Chains))
	pending := false
	for _, c := range r.Chains {
		if c.ChainID <= 0 || seen[c.ChainID] || !chainFamilyValid(family, c) {
			return false
		}
		seen[c.ChainID] = true
		if !chainOutcomeAllowed(target, c.Outcome) || (c.Code != "") != (c.Outcome == domain.EnrichmentOutcomeError) {
			return false
		}
		pending = pending || c.Outcome == domain.EnrichmentOutcomePending
	}
	return pending || target != domain.EnrichmentStatusPending
}

// addressLevelValid applies the address-level rules of the family (design §5.8 and §5.22 rule 3).
func addressLevelValid(family, target string, r *enrichmenttransition.EnrichmentTransitionResult) bool {
	if family == domain.EnrichmentFamilyDeployer {
		return r.PublicKey == "" && r.TransactionHash == "" && r.ExposedNetwork == "" && r.PublicKeyRecovery == "" &&
			relatedValid(target, r)
	}
	if len(r.RelatedAddresses) != 0 {
		return false
	}
	if target == domain.EnrichmentStatusDone {
		return recoveryValid(r)
	}
	return r.PublicKey == "" && r.TransactionHash == "" && r.ExposedNetwork == "" && r.PublicKeyRecovery == ""
}

// chainFamilyValid applies the per-chain field rules of the family (design §5.8 Chain rules, §5.22 rule 2).
func chainFamilyValid(family string, c domain.EnrichmentChain) bool {
	observed := c.Outcome == domain.EnrichmentOutcomeObserved
	if family == domain.EnrichmentFamilyHistory {
		return c.Deployer == "" && c.CreationTxHash == "" && (c.TransactionHash != "") == observed
	}
	if c.TransactionHash != "" {
		return false
	}
	if !observed {
		return c.Deployer == "" && c.CreationTxHash == ""
	}
	// An empty creation_tx_hash is absent; a whitespace-only one is present and empty, so it is rejected.
	return address.IsValidHexAddress(normalizeAddress(c.Deployer)) && (c.CreationTxHash == "" || strings.TrimSpace(c.CreationTxHash) != "")
}

// relatedValid applies design §5.22 rule 3: on DONE, exactly one deployer entry per observed chain carrying that
// chain's deployer; absent on PENDING and ERROR. Chain uniqueness and outcomes are checked by the caller.
func relatedValid(target string, r *enrichmenttransition.EnrichmentTransitionResult) bool {
	if target != domain.EnrichmentStatusDone {
		return len(r.RelatedAddresses) == 0
	}
	want := make(map[int64]string, len(r.Chains))
	for _, c := range r.Chains {
		if c.Outcome == domain.EnrichmentOutcomeObserved {
			want[c.ChainID] = normalizeAddress(c.Deployer)
		}
	}
	if len(r.RelatedAddresses) != len(want) {
		return false
	}
	for _, rel := range r.RelatedAddresses {
		deployer, ok := want[rel.ChainID]
		if !ok || rel.Role != addressv1.RelatedRoleDeployer || normalizeAddress(rel.Address) != deployer {
			return false
		}
		delete(want, rel.ChainID)
	}
	return true
}

// normalizeDeployerChains returns the chains of a deployer result with deployer and creation_tx_hash stored in the
// canonical form of design §5.22 rule 4. The input is not modified.
func normalizeDeployerChains(chains []domain.EnrichmentChain) []domain.EnrichmentChain {
	out := slices.Clone(chains)
	for i := range out {
		out[i].Deployer = normalizeAddress(out[i].Deployer)
		out[i].CreationTxHash = normalizeAddress(out[i].CreationTxHash)
	}
	return out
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
