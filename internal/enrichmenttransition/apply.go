// Package enrichmenttransition applies one Discovery enrichment command in a single transaction.
package enrichmenttransition

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"cafe-persistence/internal/domain"
	"cafe-persistence/internal/repository"
	"cafe-persistence/internal/wallettransition"
	"cafe-persistence/pkg/scan"

	addressv1 "github.com/create2-labs/cafe-contracts/observation/address/v1"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var errKeepMissing = errors.New("enrichmenttransition: keep without ledger reservation")

var errNoHistoryRow = errors.New("enrichmenttransition: history columns update affected no scan row")

// EnrichmentTransitionResult is the result body of an enrichment command (design §5.8).
type EnrichmentTransitionResult struct {
	Chains            []domain.EnrichmentChain `json:"chains"`
	RelatedAddresses  []addressv1.Related      `json:"related_addresses,omitempty"` // written by deployer only, increment 4
	PublicKey         string                   `json:"public_key,omitempty"`
	TransactionHash   string                   `json:"transaction_hash,omitempty"`
	ExposedNetwork    string                   `json:"exposed_network,omitempty"`
	PublicKeyRecovery string                   `json:"public_key_recovery,omitempty"`
}

// Command is one decoded enrichment transition.
type Command struct {
	TransitionID string
	UserID       uuid.UUID
	Family       string
	SourceStates []string
	TargetState  string
	QuotaAction  string
	Result       *EnrichmentTransitionResult
	Error        string
}

// Result is the transactional outcome. Status is nil when the row was not read.
type Result struct {
	Outcome string
	Status  *string
}

// Apply writes one enrichment transition in one transaction. A missing row is written, and an existing row moves to
// RUNNING, DONE, or ERROR. The ledger keeps or releases the credit of an ordered enrichment (design §5.21).
func Apply(db *gorm.DB, ledger repository.ScanUsageLedgerRepository, scanID, enrichmentID uuid.UUID, cmd Command) Result {
	if db == nil {
		return Result{Outcome: wallettransition.OutcomeRetryable}
	}
	var out Result
	err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		out, err = applyTx(tx, ledger, scanID, enrichmentID, cmd)
		return err
	})
	if err != nil {
		log.Error().Err(err).Str("scan_id", scanID.String()).Str("enrichment_id", enrichmentID.String()).
			Msg("enrichment transition transaction failed")
		return Result{Outcome: wallettransition.OutcomeRetryable}
	}
	return out
}

func applyTx(tx *gorm.DB, ledger repository.ScanUsageLedgerRepository, scanID, enrichmentID uuid.UUID, cmd Command) (Result, error) {
	ok, err := scanAllows(tx, scanID, cmd.UserID)
	if err != nil {
		return Result{}, err
	}
	if !ok {
		return rejected(nil), nil
	}
	row, err := findEnrichment(tx, enrichmentID)
	if err != nil {
		return Result{}, err
	}
	if row != nil {
		return applyExisting(tx, ledger, scanID, cmd, row)
	}
	return applyMissing(tx, ledger, scanID, enrichmentID, cmd)
}

// scanAllows locks the scan row and reports whether it is live, owned by the user, and SUCCESS (design §5.8, The scan check).
func scanAllows(tx *gorm.DB, scanID, userID uuid.UUID) (bool, error) {
	var ent domain.ScanResultEntity
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id = ? AND user_id = ? AND status = ?", scanID, userID, scan.StateSUCCESS).First(&ent).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("scan check: %w", err)
	}
	return true, nil
}

// findEnrichment returns the visible row of the id, or nil when there is none.
func findEnrichment(tx *gorm.DB, enrichmentID uuid.UUID) (*domain.ScanEnrichmentEntity, error) {
	var row domain.ScanEnrichmentEntity
	err := tx.Where("enrichment_id = ?", enrichmentID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read enrichment: %w", err)
	}
	return &row, nil
}

func applyMissing(tx *gorm.DB, ledger repository.ScanUsageLedgerRepository, scanID, enrichmentID uuid.UUID, cmd Command) (Result, error) {
	if cmd.TargetState == domain.EnrichmentStatusRunning || !contains(cmd.SourceStates, domain.EnrichmentStatusPending) || cmd.Result == nil {
		return rejected(nil), nil
	}
	// Discovery records every ordered deployer family as PENDING first (design §5.22 rule 5).
	if cmd.Family == domain.EnrichmentFamilyDeployer && cmd.TargetState != domain.EnrichmentStatusPending {
		return rejected(nil), nil
	}
	if cmd.TargetState == domain.EnrichmentStatusDone && !hasObservation(cmd.Result.Chains) {
		return rejected(nil), nil
	}
	chains, err := json.Marshal(nonNil(cmd.Result.Chains))
	if err != nil {
		return Result{}, fmt.Errorf("encode chains: %w", err)
	}
	row := domain.ScanEnrichmentEntity{
		EnrichmentID: enrichmentID, ScanID: scanID, Family: cmd.Family, UserID: cmd.UserID,
		Status: cmd.TargetState, Chains: string(chains), TransitionID: cmd.TransitionID,
	}
	res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	if res.Error != nil {
		return Result{}, fmt.Errorf("insert enrichment: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return applyConflict(tx, ledger, scanID, enrichmentID, cmd)
	}
	if cmd.TargetState == domain.EnrichmentStatusDone && cmd.Family == domain.EnrichmentFamilyHistory {
		if err := writeHistoryColumns(tx, scanID, cmd.Result); err != nil {
			return Result{}, err
		}
	}
	return Result{Outcome: wallettransition.OutcomeApplied, Status: &row.Status}, nil
}

// applyConflict handles an insert that affected no row: a concurrent winner is an existing row, anything else is rejected.
func applyConflict(tx *gorm.DB, ledger repository.ScanUsageLedgerRepository, scanID, enrichmentID uuid.UUID, cmd Command) (Result, error) {
	row, err := findEnrichment(tx, enrichmentID)
	if err != nil {
		return Result{}, err
	}
	if row == nil {
		log.Warn().Str("scan_id", scanID.String()).Str("enrichment_id", enrichmentID.String()).Str("family", cmd.Family).
			Msg("enrichment insert conflict without a visible row")
		return rejected(nil), nil
	}
	return applyExisting(tx, ledger, scanID, cmd, row)
}

// applyExisting applies the existing-row rules of design §5.8 and §5.9.
func applyExisting(tx *gorm.DB, ledger repository.ScanUsageLedgerRepository, scanID uuid.UUID, cmd Command, row *domain.ScanEnrichmentEntity) (Result, error) {
	status := row.Status
	if row.ScanID != scanID || row.UserID != cmd.UserID || row.Family != cmd.Family {
		return rejected(&status), nil
	}
	if row.TransitionID == cmd.TransitionID {
		return Result{Outcome: wallettransition.OutcomeAlreadyApplied, Status: &status}, nil
	}
	switch cmd.TargetState {
	case domain.EnrichmentStatusRunning:
		return applyRunning(tx, row.EnrichmentID, cmd)
	case domain.EnrichmentStatusDone:
		return applyDone(tx, ledger, scanID, cmd, row)
	case domain.EnrichmentStatusError:
		return applyError(tx, ledger, cmd, row)
	case domain.EnrichmentStatusPending:
		return classify(row, cmd), nil
	}
	return rejected(&status), nil
}

// applyRunning moves a PENDING row to RUNNING (design §5.9, Write). The update is scoped by the source states and writes
// status, transition_id and updated_at only. When it affects no row, the row is read again and classified.
func applyRunning(tx *gorm.DB, enrichmentID uuid.UUID, cmd Command) (Result, error) {
	res := tx.Model(&domain.ScanEnrichmentEntity{}).
		Where("enrichment_id = ? AND status IN ?", enrichmentID, cmd.SourceStates).
		Updates(map[string]any{"status": domain.EnrichmentStatusRunning, "transition_id": cmd.TransitionID})
	if res.Error != nil {
		return Result{}, fmt.Errorf("update enrichment to running: %w", res.Error)
	}
	if res.RowsAffected == 1 {
		status := domain.EnrichmentStatusRunning
		return Result{Outcome: wallettransition.OutcomeApplied, Status: &status}, nil
	}
	return rereadAndClassify(tx, enrichmentID, cmd)
}

// rereadAndClassify reads the row again after an update that affected no row and classifies its stored status. A row
// that is no longer visible is rejected.
func rereadAndClassify(tx *gorm.DB, enrichmentID uuid.UUID, cmd Command) (Result, error) {
	row, err := findEnrichment(tx, enrichmentID)
	if err != nil {
		return Result{}, err
	}
	if row == nil {
		return rejected(nil), nil
	}
	return classify(row, cmd), nil
}

// applyDone merges a DONE result into the stored chains (design §5.9, Chain merge) and writes the row and, for the
// history family, the history columns. A row whose status is not a source state is classified before any merge, so a
// duplicate DONE is already_terminal whatever its chains. Unreadable stored chains are rejected without any write.
func applyDone(tx *gorm.DB, ledger repository.ScanUsageLedgerRepository, scanID uuid.UUID, cmd Command, row *domain.ScanEnrichmentEntity) (Result, error) {
	status := row.Status
	if !contains(cmd.SourceStates, status) {
		return classify(row, cmd), nil
	}
	if cmd.Result == nil {
		return rejected(&status), nil
	}
	stored, ok := decodeStored(row)
	if !ok {
		return rejected(&status), nil
	}
	merged, ok := mergeChains(stored, cmd.Result.Chains)
	if !ok || !hasObservation(merged) {
		return rejected(&status), nil
	}
	if stop, err := prepareQuota(tx, ledger, row, cmd); err != nil || stop != nil {
		return derefResult(stop), err
	}
	res, err := writeTerminal(tx, row.EnrichmentID, cmd, merged)
	if err != nil || res != nil {
		return derefResult(res), err
	}
	if err := finishQuota(tx, ledger, row.EnrichmentID, cmd); err != nil {
		return Result{}, err
	}
	if cmd.Family == domain.EnrichmentFamilyHistory {
		if err := writeHistoryColumns(tx, scanID, cmd.Result); err != nil {
			return Result{}, err
		}
	}
	if cmd.Family == domain.EnrichmentFamilyDeployer {
		if err := insertDeployerRelated(tx, scanID, row.EnrichmentID, cmd.Result.RelatedAddresses, merged); err != nil {
			return Result{}, err
		}
	}
	done := domain.EnrichmentStatusDone
	return Result{Outcome: wallettransition.OutcomeApplied, Status: &done}, nil
}

// insertDeployerRelated inserts one scan_related_addresses row of role deployer per related entry, in the order of
// the merged chains (design §5.23). The creation transaction hash is the one stored on the chain of the entry.
// A row already present is kept. Nothing else is written: no scan_results column and no other related row.
func insertDeployerRelated(tx *gorm.DB, scanID, enrichmentID uuid.UUID, related []addressv1.Related, chains []domain.EnrichmentChain) error {
	for _, c := range chains {
		for _, r := range related {
			if r.ChainID != c.ChainID {
				continue
			}
			row := domain.ScanRelatedAddressEntity{
				ScanID:         scanID,
				ChainID:        c.ChainID,
				Role:           string(addressv1.RelatedRoleDeployer),
				Address:        strings.ToLower(strings.TrimSpace(r.Address)),
				EnrichmentID:   &enrichmentID,
				CreationTxHash: c.CreationTxHash,
			}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
				return fmt.Errorf("insert deployer related address: %w", err)
			}
		}
	}
	return nil
}

// applyError fails a PENDING or RUNNING row (design §5.9, Chain merge): the body chains replace the stored pending
// chains, every chain still pending becomes error, settled chains are kept, and no history column is written. The credit
// of the enrichment is released with the write when the command asks for it.
// A command without a result has no body chains.
func applyError(tx *gorm.DB, ledger repository.ScanUsageLedgerRepository, cmd Command, row *domain.ScanEnrichmentEntity) (Result, error) {
	status := row.Status
	if !contains(cmd.SourceStates, status) {
		return classify(row, cmd), nil
	}
	stored, ok := decodeStored(row)
	if !ok {
		return rejected(&status), nil
	}
	var body []domain.EnrichmentChain
	if cmd.Result != nil {
		body = cmd.Result.Chains
	}
	merged, ok := replacePending(stored, body)
	if !ok {
		return rejected(&status), nil
	}
	for i := range merged {
		if merged[i].Outcome == domain.EnrichmentOutcomePending {
			merged[i] = domain.EnrichmentChain{ChainID: merged[i].ChainID, Outcome: domain.EnrichmentOutcomeError}
		}
	}
	if stop, err := prepareQuota(tx, ledger, row, cmd); err != nil || stop != nil {
		return derefResult(stop), err
	}
	res, err := writeTerminal(tx, row.EnrichmentID, cmd, merged)
	if err != nil || res != nil {
		return derefResult(res), err
	}
	if err := finishQuota(tx, ledger, row.EnrichmentID, cmd); err != nil {
		return Result{}, err
	}
	failed := domain.EnrichmentStatusError
	return Result{Outcome: wallettransition.OutcomeApplied, Status: &failed}, nil
}

// prepareQuota applies design §5.21 rule 4 before the write. It returns a result when the command must stop: a keep or
// release without a ledger is retryable, and so is a keep whose ledger row of the enrichment is missing.
func prepareQuota(tx *gorm.DB, ledger repository.ScanUsageLedgerRepository, row *domain.ScanEnrichmentEntity, cmd Command) (*Result, error) {
	if cmd.QuotaAction == wallettransition.QuotaNone {
		return nil, nil
	}
	status := row.Status
	stop := &Result{Outcome: wallettransition.OutcomeRetryable, Status: &status}
	if ledger == nil {
		return stop, nil
	}
	if cmd.QuotaAction != wallettransition.QuotaKeep {
		return nil, nil
	}
	has, err := ledger.HasSuccessUsageForScanInTx(tx, row.EnrichmentID)
	if err != nil {
		return nil, fmt.Errorf("read enrichment ledger row: %w", err)
	}
	if !has {
		noteKeepMissing(row.ScanID, row.EnrichmentID)
		return stop, nil
	}
	return nil, nil
}

// finishQuota applies design §5.21 rule 5 once the write took effect, in the same transaction: release deletes the
// ledger row of the enrichment, and keep checks that it is still there. The ledger row of the scan is never touched.
func finishQuota(tx *gorm.DB, ledger repository.ScanUsageLedgerRepository, enrichmentID uuid.UUID, cmd Command) error {
	switch cmd.QuotaAction {
	case wallettransition.QuotaRelease:
		if err := ledger.ReleaseSuccessUsageByScanIDInTx(tx, enrichmentID); err != nil {
			return fmt.Errorf("release enrichment credit: %w", err)
		}
	case wallettransition.QuotaKeep:
		has, err := ledger.HasSuccessUsageForScanInTx(tx, enrichmentID)
		if err != nil {
			return fmt.Errorf("read enrichment ledger row: %w", err)
		}
		if !has {
			return errKeepMissing
		}
	}
	return nil
}

func noteKeepMissing(scanID, enrichmentID uuid.UUID) {
	log.Warn().Str("scan_id", scanID.String()).Str("enrichment_id", enrichmentID.String()).
		Msg("enrichment transition keep without ledger reservation")
}

// decodeStored decodes the stored chains of a row. It logs and reports false when they are unreadable.
func decodeStored(row *domain.ScanEnrichmentEntity) ([]domain.EnrichmentChain, bool) {
	stored, err := row.DecodeChains()
	if err != nil {
		log.Error().Err(err).Str("enrichment_id", row.EnrichmentID.String()).Msg("stored enrichment chains are unreadable")
		return nil, false
	}
	return stored, true
}

// writeTerminal writes the terminal status, transition id, chains and error of the command, scoped by the source
// states. It returns a non-nil result when the update affected no row and the row was classified again.
func writeTerminal(tx *gorm.DB, enrichmentID uuid.UUID, cmd Command, chains []domain.EnrichmentChain) (*Result, error) {
	encoded, err := json.Marshal(chains)
	if err != nil {
		return nil, fmt.Errorf("encode chains: %w", err)
	}
	res := tx.Model(&domain.ScanEnrichmentEntity{}).
		Where("enrichment_id = ? AND status IN ?", enrichmentID, cmd.SourceStates).
		Updates(map[string]any{
			"status": cmd.TargetState, "transition_id": cmd.TransitionID,
			"chains": string(encoded), "error": cmd.Error,
		})
	if res.Error != nil {
		return nil, fmt.Errorf("update enrichment to %s: %w", cmd.TargetState, res.Error)
	}
	if res.RowsAffected > 0 {
		return nil, nil
	}
	out, err := rereadAndClassify(tx, enrichmentID, cmd)
	return &out, err
}

func derefResult(r *Result) Result {
	if r == nil {
		return Result{}
	}
	return *r
}

// mergeChains is replacePending, and it also reports false when a chain is still pending after the merge.
func mergeChains(stored, body []domain.EnrichmentChain) ([]domain.EnrichmentChain, bool) {
	merged, ok := replacePending(stored, body)
	if !ok || slices.ContainsFunc(merged, func(c domain.EnrichmentChain) bool { return c.Outcome == domain.EnrichmentOutcomePending }) {
		return nil, false
	}
	return merged, true
}

// replacePending replaces, in place, each stored pending chain named by the body. It reports false when a body chain
// matches no stored pending chain. The inputs are not modified.
func replacePending(stored, body []domain.EnrichmentChain) ([]domain.EnrichmentChain, bool) {
	merged := append([]domain.EnrichmentChain(nil), stored...)
	for _, b := range body {
		i := slices.IndexFunc(merged, func(c domain.EnrichmentChain) bool {
			return c.ChainID == b.ChainID && c.Outcome == domain.EnrichmentOutcomePending
		})
		if i < 0 {
			return nil, false
		}
		merged[i] = b
	}
	return merged, true
}

// classify maps the stored status of a row that a command did not change (design §5.9, Write).
func classify(row *domain.ScanEnrichmentEntity, cmd Command) Result {
	status := row.Status
	switch {
	case cmd.TargetState == domain.EnrichmentStatusRunning && status == domain.EnrichmentStatusRunning,
		cmd.TargetState == domain.EnrichmentStatusPending && status == domain.EnrichmentStatusRunning:
		return Result{Outcome: wallettransition.OutcomeAlreadyRunning, Status: &status}
	case status == domain.EnrichmentStatusDone || status == domain.EnrichmentStatusError:
		return Result{Outcome: wallettransition.OutcomeAlreadyTerminal, Status: &status}
	}
	return rejected(&status)
}

// writeHistoryColumns writes the four history columns of the scan row and no other (design §5.9, History columns).
func writeHistoryColumns(tx *gorm.DB, scanID uuid.UUID, r *EnrichmentTransitionResult) error {
	res := tx.Model(&domain.ScanResultEntity{}).Where("id = ?", scanID).Updates(map[string]any{
		"public_key":          r.PublicKey,
		"transaction_hash":    r.TransactionHash,
		"exposed_network":     r.ExposedNetwork,
		"public_key_recovery": r.PublicKeyRecovery,
	})
	if res.Error != nil {
		return fmt.Errorf("write history columns: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return errNoHistoryRow
	}
	return nil
}

// hasObservation reports whether a chain is observed or not_observed (ADR §4.2: a DONE is never all error).
func hasObservation(chains []domain.EnrichmentChain) bool {
	for _, c := range chains {
		if c.Outcome == domain.EnrichmentOutcomeObserved || c.Outcome == domain.EnrichmentOutcomeNotObserved {
			return true
		}
	}
	return false
}

func rejected(status *string) Result {
	return Result{Outcome: wallettransition.OutcomeRejected, Status: status}
}

func nonNil(chains []domain.EnrichmentChain) []domain.EnrichmentChain {
	if chains == nil {
		return []domain.EnrichmentChain{}
	}
	return chains
}

func contains(states []string, want string) bool {
	for _, s := range states {
		if s == want {
			return true
		}
	}
	return false
}
