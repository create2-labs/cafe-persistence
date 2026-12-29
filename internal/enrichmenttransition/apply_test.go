package enrichmenttransition

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
	"time"

	"cafe-persistence/internal/domain"
	"cafe-persistence/internal/repository"
	"cafe-persistence/internal/wallettransition"
	"cafe-persistence/pkg/scan"

	addressv1 "github.com/create2-labs/cafe-contracts/observation/address/v1"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func openDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+uuid.NewString()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&domain.ScanResultEntity{}, &domain.ScanEnrichmentEntity{}, &domain.ScanUsageEventEntity{}); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	return db
}

func seedScan(t *testing.T, db *gorm.DB, user uuid.UUID, status string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if err := db.Create(&domain.ScanResultEntity{ID: id, UserID: user, Address: "0xabc0000000000000000000000000000000000001", Status: status}).Error; err != nil {
		t.Fatal(err)
	}
	return id
}

func pendingCmd(user uuid.UUID, transitionID string) Command {
	return Command{
		TransitionID: transitionID, UserID: user, Family: domain.EnrichmentFamilyHistory,
		SourceStates: []string{domain.EnrichmentStatusPending}, TargetState: domain.EnrichmentStatusPending, QuotaAction: "none",
		Result: &EnrichmentTransitionResult{Chains: []domain.EnrichmentChain{
			{ChainID: 10, Outcome: domain.EnrichmentOutcomeNotObserved},
			{ChainID: 1, Outcome: domain.EnrichmentOutcomePending},
		}},
	}
}

func countEnrichments(t *testing.T, db *gorm.DB, scanID uuid.UUID) int64 {
	t.Helper()
	var n int64
	if err := db.Unscoped().Model(&domain.ScanEnrichmentEntity{}).Where("scan_id = ?", scanID).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

// Design §5.8, Missing enrichment: target PENDING inserts the row.
func TestApplyEnrichmentTransition_CreatesMissingPending(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	scanID, enrichmentID := seedScan(t, db, user, scan.StateSUCCESS), uuid.New()

	res := Apply(db, nil, scanID, enrichmentID, pendingCmd(user, "t-1"))
	if res.Outcome != wallettransition.OutcomeApplied || res.Status == nil || *res.Status != domain.EnrichmentStatusPending {
		t.Fatalf("result %+v", res)
	}
	var row domain.ScanEnrichmentEntity
	if err := db.Where("enrichment_id = ?", enrichmentID).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	chains, err := row.DecodeChains()
	if err != nil || len(chains) != 2 || chains[0].ChainID != 10 || chains[1].ChainID != 1 {
		t.Fatalf("chains %+v err %v (body order expected)", chains, err)
	}
	if row.ScanID != scanID || row.UserID != user || row.Family != domain.EnrichmentFamilyHistory ||
		row.Status != domain.EnrichmentStatusPending || row.Error != "" || row.TransitionID != "t-1" {
		t.Fatalf("row %+v", row)
	}
}

// Design §5.8 and §5.9 (History columns): DONE creation writes the history columns of the scan in the same transaction.
func TestApplyEnrichmentTransition_CreatesMissingDoneWritesHistoryColumns(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	scanID := seedScan(t, db, user, scan.StateSUCCESS)
	cmd := pendingCmd(user, "t-done")
	cmd.TargetState = domain.EnrichmentStatusDone
	cmd.Result = &EnrichmentTransitionResult{
		Chains:            []domain.EnrichmentChain{{ChainID: 1, Outcome: domain.EnrichmentOutcomeObserved, TransactionHash: "0xaaa"}},
		PublicKey:         "04abcd",
		TransactionHash:   "0xaaa",
		ExposedNetwork:    "ethereum",
		PublicKeyRecovery: "recovered",
	}

	res := Apply(db, nil, scanID, uuid.New(), cmd)
	if res.Outcome != wallettransition.OutcomeApplied || res.Status == nil || *res.Status != domain.EnrichmentStatusDone {
		t.Fatalf("result %+v", res)
	}
	var s domain.ScanResultEntity
	if err := db.Where("id = ?", scanID).First(&s).Error; err != nil {
		t.Fatal(err)
	}
	if s.PublicKey != "04abcd" || s.TransactionHash != "0xaaa" || s.ExposedNetwork != "ethereum" || string(s.PublicKeyRecovery) != "recovered" {
		t.Fatalf("history columns %+v", s)
	}
	if s.Status != scan.StateSUCCESS || s.Chains != "" {
		t.Fatalf("other scan columns written: %+v", s)
	}
}

// Design §5.8: ERROR creation (direct record, every chain in error) writes no history column.
func TestApplyEnrichmentTransition_CreatesMissingErrorWritesNoHistoryColumns(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	scanID := seedScan(t, db, user, scan.StateSUCCESS)
	cmd := pendingCmd(user, "t-err")
	cmd.TargetState = domain.EnrichmentStatusError
	cmd.Error = "nonce unread"
	cmd.Result = &EnrichmentTransitionResult{Chains: []domain.EnrichmentChain{{ChainID: 1, Outcome: domain.EnrichmentOutcomeError, Code: "nonce_unread"}}}

	res := Apply(db, nil, scanID, uuid.New(), cmd)
	if res.Outcome != wallettransition.OutcomeApplied || res.Status == nil || *res.Status != domain.EnrichmentStatusError {
		t.Fatalf("result %+v", res)
	}
	var s domain.ScanResultEntity
	if err := db.Where("id = ?", scanID).First(&s).Error; err != nil {
		t.Fatal(err)
	}
	if s.PublicKey != "" || s.TransactionHash != "" || s.ExposedNetwork != "" || s.PublicKeyRecovery != "" {
		t.Fatalf("history columns written on ERROR: %+v", s)
	}
}

// Design §5.8: RUNNING, or ERROR without result, on a missing enrichment is rejected and creates nothing.
func TestApplyEnrichmentTransition_MissingRunningOrBareErrorIsRejected(t *testing.T) {
	cases := map[string]func(c *Command){
		"running on a missing row": func(c *Command) { c.TargetState = domain.EnrichmentStatusRunning; c.Result = nil },
		"error without result": func(c *Command) {
			c.TargetState = domain.EnrichmentStatusError
			c.Error = "abandoned"
			c.Result = nil
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			db := openDB(t)
			user := uuid.New()
			scanID := seedScan(t, db, user, scan.StateSUCCESS)
			cmd := pendingCmd(user, "t-x")
			mutate(&cmd)
			if res := Apply(db, nil, scanID, uuid.New(), cmd); res.Outcome != wallettransition.OutcomeRejected {
				t.Fatalf("result %+v", res)
			}
			if n := countEnrichments(t, db, scanID); n != 0 {
				t.Fatalf("rows = %d", n)
			}
		})
	}
}

// Design §5.8, The scan check (OP-5.5 (c)): a missing, soft-deleted, foreign, or not-SUCCESS scan rejects every target and writes nothing.
func TestApplyEnrichmentTransition_ScanCheckRejectsWithoutWrite(t *testing.T) {
	user := uuid.New()
	cases := map[string]func(t *testing.T, db *gorm.DB) uuid.UUID{
		"missing scan": func(t *testing.T, db *gorm.DB) uuid.UUID { return uuid.New() },
		"soft-deleted scan": func(t *testing.T, db *gorm.DB) uuid.UUID {
			id := seedScan(t, db, user, scan.StateSUCCESS)
			if err := db.Delete(&domain.ScanResultEntity{}, "id = ?", id).Error; err != nil {
				t.Fatal(err)
			}
			return id
		},
		"scan of another user": func(t *testing.T, db *gorm.DB) uuid.UUID { return seedScan(t, db, uuid.New(), scan.StateSUCCESS) },
		"scan not SUCCESS":     func(t *testing.T, db *gorm.DB) uuid.UUID { return seedScan(t, db, user, scan.StateRUNNING) },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			for _, target := range []string{domain.EnrichmentStatusPending, domain.EnrichmentStatusDone, domain.EnrichmentStatusError} {
				db := openDB(t)
				scanID := setup(t, db)
				cmd := pendingCmd(user, "t-1")
				cmd.TargetState = target
				res := Apply(db, nil, scanID, uuid.New(), cmd)
				if res.Outcome != wallettransition.OutcomeRejected || res.Status != nil {
					t.Fatalf("%s: result %+v", target, res)
				}
				if n := countEnrichments(t, db, scanID); n != 0 {
					t.Fatalf("%s: rows = %d", target, n)
				}
				var s domain.ScanResultEntity
				if err := db.Unscoped().Where("id = ?", scanID).First(&s).Error; err == nil && (s.PublicKey != "" || s.PublicKeyRecovery != "") {
					t.Fatalf("%s: history columns written: %+v", target, s)
				}
			}
		})
	}
}

// Design §5.8, Soft-deleted enrichment: an insert that meets a soft-deleted row, or a (scan_id, family) conflict under another
// id, affects no row; the re-read finds nothing and the command is rejected, the stored row untouched.
func TestApplyEnrichmentTransition_InsertConflictWithoutVisibleRowIsRejected(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	scanID := seedScan(t, db, user, scan.StateSUCCESS)

	t.Run("soft-deleted enrichment with the same id", func(t *testing.T) {
		id := uuid.New()
		if err := db.Create(&domain.ScanEnrichmentEntity{
			EnrichmentID: id, ScanID: scanID, Family: "other", UserID: user, Status: domain.EnrichmentStatusPending, Chains: "[]", TransitionID: "old",
		}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Delete(&domain.ScanEnrichmentEntity{}, "enrichment_id = ?", id).Error; err != nil {
			t.Fatal(err)
		}
		cmd := pendingCmd(user, "t-new")
		cmd.Family = "other"
		if res := Apply(db, nil, scanID, id, cmd); res.Outcome != wallettransition.OutcomeRejected {
			t.Fatalf("result %+v", res)
		}
		var row domain.ScanEnrichmentEntity
		if err := db.Unscoped().Where("enrichment_id = ?", id).First(&row).Error; err != nil || !row.DeletedAt.Valid || row.TransitionID != "old" {
			t.Fatalf("stored row changed: %+v err %v", row, err)
		}
	})

	t.Run("same scan and family under another id", func(t *testing.T) {
		winner := uuid.New()
		if err := db.Create(&domain.ScanEnrichmentEntity{
			EnrichmentID: winner, ScanID: scanID, Family: domain.EnrichmentFamilyHistory, UserID: user,
			Status: domain.EnrichmentStatusPending, Chains: "[]", TransitionID: "winner",
		}).Error; err != nil {
			t.Fatal(err)
		}
		if res := Apply(db, nil, scanID, uuid.New(), pendingCmd(user, "t-loser")); res.Outcome != wallettransition.OutcomeRejected {
			t.Fatalf("result %+v", res)
		}
		var row domain.ScanEnrichmentEntity
		if err := db.Where("enrichment_id = ?", winner).First(&row).Error; err != nil || row.TransitionID != "winner" {
			t.Fatalf("winner changed: %+v err %v", row, err)
		}
		if n := countEnrichments(t, db, scanID); n != 2 {
			t.Fatalf("rows = %d", n)
		}
	})
}

func doneCmd(user uuid.UUID, transitionID string, chains ...domain.EnrichmentChain) Command {
	c := pendingCmd(user, transitionID)
	c.TargetState = domain.EnrichmentStatusDone
	c.Result = &EnrichmentTransitionResult{Chains: chains, PublicKeyRecovery: "unresolved"}
	return c
}

func seedEnrichment(t *testing.T, db *gorm.DB, scanID, user uuid.UUID, status string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	row := domain.ScanEnrichmentEntity{
		EnrichmentID: id, ScanID: scanID, Family: domain.EnrichmentFamilyHistory, UserID: user, Status: status,
		Chains: `[{"chain_id":1,"outcome":"not_observed"}]`, TransitionID: "t-seed",
	}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	return id
}

// CA4.3, CA4.7, CA4.9: DONE on a missing row creates it, keeps body order, and replays as already_applied.
func TestApplyEnrichmentTransition_CreatesMissingDoneUnresolvedAndReplays(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	scanID, id := seedScan(t, db, user, scan.StateSUCCESS), uuid.New()
	cmd := doneCmd(user, "t-d",
		domain.EnrichmentChain{ChainID: 10, Outcome: domain.EnrichmentOutcomeNotObserved},
		domain.EnrichmentChain{ChainID: 1, Outcome: domain.EnrichmentOutcomeError, Code: "rpc_unavailable"})

	res := Apply(db, nil, scanID, id, cmd)
	if res.Outcome != wallettransition.OutcomeApplied || res.Status == nil || *res.Status != domain.EnrichmentStatusDone {
		t.Fatalf("result %+v", res)
	}
	var row domain.ScanEnrichmentEntity
	if err := db.Where("enrichment_id = ?", id).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	chains, err := row.DecodeChains()
	if err != nil || len(chains) != 2 || chains[0].ChainID != 10 || row.TransitionID != "t-d" || row.Error != "" {
		t.Fatalf("row %+v chains %+v err %v", row, chains, err)
	}
	var s domain.ScanResultEntity
	if err := db.Where("id = ?", scanID).First(&s).Error; err != nil {
		t.Fatal(err)
	}
	if s.PublicKey != "" || s.TransactionHash != "" || s.ExposedNetwork != "" || string(s.PublicKeyRecovery) != "unresolved" {
		t.Fatalf("history columns %+v", s)
	}
	res = Apply(db, nil, scanID, id, cmd)
	if res.Outcome != wallettransition.OutcomeAlreadyApplied || res.Status == nil || *res.Status != domain.EnrichmentStatusDone {
		t.Fatalf("replay %+v", res)
	}
}

// Design §5.8, Missing-row rules: a DONE without a chain observed or not_observed is rejected before the insert; with only
// not_observed chains it is created.
func TestApplyEnrichmentTransition_MissingDoneNeedsObservedOrNotObservedChain(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	scanID := seedScan(t, db, user, scan.StateSUCCESS)
	allError := doneCmd(user, "t-e", domain.EnrichmentChain{ChainID: 1, Outcome: domain.EnrichmentOutcomeError, Code: "rpc_unavailable"})
	res := Apply(db, nil, scanID, uuid.New(), allError)
	if res.Outcome != wallettransition.OutcomeRejected || res.Status != nil || countEnrichments(t, db, scanID) != 0 {
		t.Fatalf("all-error DONE: %+v", res)
	}
	var s domain.ScanResultEntity
	if err := db.Where("id = ?", scanID).First(&s).Error; err != nil || s.PublicKeyRecovery != "" {
		t.Fatalf("history columns written: %+v err %v", s, err)
	}
	ok := doneCmd(user, "t-n", domain.EnrichmentChain{ChainID: 1, Outcome: domain.EnrichmentOutcomeNotObserved})
	if res := Apply(db, nil, scanID, uuid.New(), ok); res.Outcome != wallettransition.OutcomeApplied {
		t.Fatalf("not_observed DONE: %+v", res)
	}
}

// Design §5.8, Existing enrichment: an all-error DONE is rejected on a PENDING row (no observation after the merge) and already_terminal on a terminal row
// (classification precedes the merge, design §5.12); another id with target PENDING on a terminal row is already_terminal.
func TestApplyEnrichmentTransition_ExistingRowAllErrorDoneAndLatePending(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	errChain := domain.EnrichmentChain{ChainID: 1, Outcome: domain.EnrichmentOutcomeError, Code: "nonce_unread"}
	for _, status := range []string{domain.EnrichmentStatusPending, domain.EnrichmentStatusDone, domain.EnrichmentStatusError} {
		cmds := map[string]Command{"DONE all error": doneCmd(user, "t-new", errChain)}
		for name, cmd := range cmds {
			sid := seedScan(t, db, user, scan.StateSUCCESS)
			id := seedEnrichment(t, db, sid, user, status)
			res := Apply(db, nil, sid, id, cmd)
			want := wallettransition.OutcomeRejected
			if name == "DONE all error" && status != domain.EnrichmentStatusPending {
				want = wallettransition.OutcomeAlreadyTerminal
			}
			if res.Outcome != want || res.Status == nil || *res.Status != status {
				t.Fatalf("%s on %s: %+v, want %s", name, status, res, want)
			}
			var row domain.ScanEnrichmentEntity
			if err := db.Where("enrichment_id = ?", id).First(&row).Error; err != nil || row.Status != status || row.TransitionID != "t-seed" {
				t.Fatalf("%s on %s changed the row: %+v", name, status, row)
			}
		}
	}
	for _, status := range []string{domain.EnrichmentStatusDone, domain.EnrichmentStatusError} {
		sid := seedScan(t, db, user, scan.StateSUCCESS)
		id := seedEnrichment(t, db, sid, user, status)
		res := Apply(db, nil, sid, id, pendingCmd(user, "t-late"))
		if res.Outcome != wallettransition.OutcomeAlreadyTerminal || res.Status == nil || *res.Status != status {
			t.Fatalf("PENDING on %s: %+v", status, res)
		}
	}
}

func runningCmd(user uuid.UUID, transitionID string) Command {
	c := pendingCmd(user, transitionID)
	c.TargetState, c.Result = domain.EnrichmentStatusRunning, nil
	return c
}

func readEnrichment(t *testing.T, db *gorm.DB, id uuid.UUID) domain.ScanEnrichmentEntity {
	t.Helper()
	var row domain.ScanEnrichmentEntity
	if err := db.Where("enrichment_id = ?", id).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

// Design §5.9 Write, CA4.2: RUNNING on a PENDING row applies; status, transition_id and updated_at change, chains and error do not.
func TestApplyEnrichmentTransition_RunningOnPendingApplies(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	scanID := seedScan(t, db, user, scan.StateSUCCESS)
	id := seedEnrichment(t, db, scanID, user, domain.EnrichmentStatusPending)
	before := readEnrichment(t, db, id)
	var scanBefore domain.ScanResultEntity
	if err := db.Where("id = ?", scanID).First(&scanBefore).Error; err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)

	res := Apply(db, nil, scanID, id, runningCmd(user, "t-run"))
	if res.Outcome != wallettransition.OutcomeApplied || res.Status == nil || *res.Status != domain.EnrichmentStatusRunning {
		t.Fatalf("result %+v", res)
	}
	after := readEnrichment(t, db, id)
	if after.Status != domain.EnrichmentStatusRunning || after.TransitionID != "t-run" || !after.UpdatedAt.After(before.UpdatedAt) {
		t.Fatalf("row %+v, before %+v", after, before)
	}
	if after.Chains != before.Chains || after.Error != before.Error {
		t.Fatalf("chains or error changed: %+v", after)
	}
	var scanAfter domain.ScanResultEntity
	if err := db.Where("id = ?", scanID).First(&scanAfter).Error; err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(scanBefore, scanAfter) {
		t.Fatalf("scan_results changed: %+v -> %+v", scanBefore, scanAfter)
	}
	if res := Apply(db, nil, scanID, id, runningCmd(user, "t-run")); res.Outcome != wallettransition.OutcomeAlreadyApplied {
		t.Fatalf("replay %+v", res)
	}
}

// Design §5.9 (classify), §5.12: RUNNING with a new id on RUNNING is already_running; on DONE or ERROR already_terminal;
// the row is unchanged in both cases.
func TestApplyEnrichmentTransition_RunningOnRunningOrTerminal(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	want := map[string]string{
		domain.EnrichmentStatusRunning: wallettransition.OutcomeAlreadyRunning,
		domain.EnrichmentStatusDone:    wallettransition.OutcomeAlreadyTerminal,
		domain.EnrichmentStatusError:   wallettransition.OutcomeAlreadyTerminal,
	}
	for status, outcome := range want {
		scanID := seedScan(t, db, user, scan.StateSUCCESS)
		id := seedEnrichment(t, db, scanID, user, status)
		before := readEnrichment(t, db, id)
		res := Apply(db, nil, scanID, id, runningCmd(user, "t-late"))
		if res.Outcome != outcome || res.Status == nil || *res.Status != status {
			t.Fatalf("RUNNING on %s: %+v", status, res)
		}
		after := readEnrichment(t, db, id)
		if after.Status != status || after.TransitionID != "t-seed" || after.Chains != before.Chains || !after.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("RUNNING on %s changed the row: %+v", status, after)
		}
	}
}

// Design §5.9 (soft-deleted row gives rejected), §5.8: RUNNING for a soft-deleted enrichment or a foreign scan, user or
// family is rejected and writes nothing.
func TestApplyEnrichmentTransition_RunningRejections(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	deletedScan := seedScan(t, db, user, scan.StateSUCCESS)
	scanID := seedScan(t, db, user, scan.StateSUCCESS)

	deleted := seedEnrichment(t, db, deletedScan, user, domain.EnrichmentStatusPending)
	if err := db.Where("enrichment_id = ?", deleted).Delete(&domain.ScanEnrichmentEntity{}).Error; err != nil {
		t.Fatal(err)
	}
	if res := Apply(db, nil, deletedScan, deleted, runningCmd(user, "t-d")); res.Outcome != wallettransition.OutcomeRejected {
		t.Fatalf("soft-deleted: %+v", res)
	}
	var raw domain.ScanEnrichmentEntity
	if err := db.Unscoped().Where("enrichment_id = ?", deleted).First(&raw).Error; err != nil || raw.Status != domain.EnrichmentStatusPending {
		t.Fatalf("soft-deleted row written: %+v err %v", raw, err)
	}

	id := seedEnrichment(t, db, scanID, user, domain.EnrichmentStatusPending)
	otherScan := seedScan(t, db, user, scan.StateSUCCESS)
	otherUser := uuid.New()
	foreignUserScan := seedScan(t, db, otherUser, scan.StateSUCCESS)
	wrongFamily := runningCmd(user, "t-f")
	wrongFamily.Family = "deployer"
	cases := map[string]struct {
		scanID uuid.UUID
		cmd    Command
	}{
		"foreign scan":      {otherScan, runningCmd(user, "t-1")},
		"foreign user":      {scanID, runningCmd(otherUser, "t-2")},
		"user not the scan": {foreignUserScan, runningCmd(user, "t-3")},
		"foreign family":    {scanID, wrongFamily},
	}
	for name, c := range cases {
		res := Apply(db, nil, c.scanID, id, c.cmd)
		if res.Outcome != wallettransition.OutcomeRejected {
			t.Fatalf("%s: %+v", name, res)
		}
		if row := readEnrichment(t, db, id); row.Status != domain.EnrichmentStatusPending || row.TransitionID != "t-seed" {
			t.Fatalf("%s changed the row: %+v", name, row)
		}
	}
}

func seedChainsEnrichment(t *testing.T, db *gorm.DB, scanID, user uuid.UUID, status, chains string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	row := domain.ScanEnrichmentEntity{
		EnrichmentID: id, ScanID: scanID, Family: domain.EnrichmentFamilyHistory, UserID: user, Status: status,
		Chains: chains, TransitionID: "t-seed",
	}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	return id
}

func readScan(t *testing.T, db *gorm.DB, id uuid.UUID) domain.ScanResultEntity {
	t.Helper()
	var s domain.ScanResultEntity
	if err := db.Where("id = ?", id).First(&s).Error; err != nil {
		t.Fatal(err)
	}
	return s
}

const openChains = `[{"chain_id":1,"outcome":"pending"},{"chain_id":10,"outcome":"not_observed"},{"chain_id":137,"outcome":"pending"}]`

// CA4.3, CA4.2, design §5.9 (Chain merge, Write, History columns): DONE on a PENDING row merges the pending chains in
// the stored order, sets status, error and transition_id, and writes the four history columns.
func TestApplyEnrichmentTransition_DoneMergesPendingChainsAndWritesHistory(t *testing.T) {
	for _, source := range []string{domain.EnrichmentStatusPending, domain.EnrichmentStatusRunning} {
		db := openDB(t)
		user := uuid.New()
		scanID := seedScan(t, db, user, scan.StateSUCCESS)
		id := seedChainsEnrichment(t, db, scanID, user, source, openChains)
		cmd := doneCmd(user, "t-done",
			domain.EnrichmentChain{ChainID: 137, Outcome: domain.EnrichmentOutcomeObserved, TransactionHash: "0xaaa"},
			domain.EnrichmentChain{ChainID: 1, Outcome: domain.EnrichmentOutcomeNotObserved})
		cmd.SourceStates = []string{source}
		cmd.Result.PublicKey, cmd.Result.TransactionHash, cmd.Result.ExposedNetwork = "04abcd", "0xaaa", "polygon"
		cmd.Result.PublicKeyRecovery = "recovered"

		res := Apply(db, nil, scanID, id, cmd)
		if res.Outcome != wallettransition.OutcomeApplied || res.Status == nil || *res.Status != domain.EnrichmentStatusDone {
			t.Fatalf("from %s: %+v", source, res)
		}
		row := readEnrichment(t, db, id)
		chains, err := row.DecodeChains()
		want := []domain.EnrichmentChain{
			{ChainID: 1, Outcome: domain.EnrichmentOutcomeNotObserved},
			{ChainID: 10, Outcome: domain.EnrichmentOutcomeNotObserved},
			{ChainID: 137, Outcome: domain.EnrichmentOutcomeObserved, TransactionHash: "0xaaa"},
		}
		if err != nil || !reflect.DeepEqual(chains, want) {
			t.Fatalf("from %s: chains %+v err %v, want %+v (stored order)", source, chains, err, want)
		}
		if row.Status != domain.EnrichmentStatusDone || row.Error != "" || row.TransitionID != "t-done" {
			t.Fatalf("from %s: row %+v", source, row)
		}
		s := readScan(t, db, scanID)
		if s.PublicKey != "04abcd" || s.TransactionHash != "0xaaa" || s.ExposedNetwork != "polygon" || string(s.PublicKeyRecovery) != "recovered" {
			t.Fatalf("from %s: history columns %+v", source, s)
		}
	}
}

// CA5.6, ET6: the four history columns are the only scan_results columns the DONE merge writes.
func TestApplyEnrichmentTransition_DoneWritesOnlyTheFourHistoryColumns(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	scanID := seedScan(t, db, user, scan.StateSUCCESS)
	const kept = `[{"chain_id":1}]`
	if err := db.Model(&domain.ScanResultEntity{}).Where("id = ?", scanID).Updates(map[string]any{
		"account_type": "eoa", "chains": kept, "unobserved_chain_ids": "[10]", "anomalies": "[]", "risk_score": 0.5,
		"key_exposed": true, "error": "kept", "transition_id": "t-wallet",
	}).Error; err != nil {
		t.Fatal(err)
	}
	id := seedChainsEnrichment(t, db, scanID, user, domain.EnrichmentStatusPending, openChains)
	before := readScan(t, db, scanID)

	cmd := doneCmd(user, "t-done",
		domain.EnrichmentChain{ChainID: 1, Outcome: domain.EnrichmentOutcomeObserved, TransactionHash: "0xaaa"},
		domain.EnrichmentChain{ChainID: 137, Outcome: domain.EnrichmentOutcomeNotObserved})
	cmd.Result.PublicKey, cmd.Result.TransactionHash, cmd.Result.ExposedNetwork = "04abcd", "0xaaa", "ethereum"
	cmd.Result.PublicKeyRecovery = "recovered"
	if res := Apply(db, nil, scanID, id, cmd); res.Outcome != wallettransition.OutcomeApplied {
		t.Fatalf("result %+v", res)
	}

	after := readScan(t, db, scanID)
	if after.PublicKey != "04abcd" || after.TransactionHash != "0xaaa" || after.ExposedNetwork != "ethereum" || string(after.PublicKeyRecovery) != "recovered" {
		t.Fatalf("history columns not written: %+v", after)
	}
	for _, s := range []*domain.ScanResultEntity{&before, &after} {
		s.PublicKey, s.TransactionHash, s.ExposedNetwork, s.PublicKeyRecovery = "", "", "", ""
		s.UpdatedAt = time.Time{}
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("a scan_results column other than the four history columns changed:\nbefore %+v\nafter  %+v", before, after)
	}
}

// Design §5.9 (Chain merge): each rejected merge leaves the enrichment row and the history columns unchanged.
func TestApplyEnrichmentTransition_DoneMergeRejections(t *testing.T) {
	obs := func(id int64) domain.EnrichmentChain {
		return domain.EnrichmentChain{ChainID: id, Outcome: domain.EnrichmentOutcomeObserved, TransactionHash: "0xaaa"}
	}
	notObs := func(id int64) domain.EnrichmentChain {
		return domain.EnrichmentChain{ChainID: id, Outcome: domain.EnrichmentOutcomeNotObserved}
	}
	errChain := func(id int64) domain.EnrichmentChain {
		return domain.EnrichmentChain{ChainID: id, Outcome: domain.EnrichmentOutcomeError, Code: "rpc_unavailable"}
	}
	cases := map[string][]domain.EnrichmentChain{
		"chain not stored":              {obs(1), notObs(137), obs(5)},
		"chain already not_observed":    {obs(1), notObs(137), notObs(10)},
		"a chain stays pending":         {obs(1)},
		"no observed or not_observed":   {errChain(1), errChain(137)},
		"duplicate chain after a match": {obs(1), obs(1)},
	}
	for name, chains := range cases {
		db := openDB(t)
		user := uuid.New()
		scanID := seedScan(t, db, user, scan.StateSUCCESS)
		stored := openChains
		if name == "no observed or not_observed" {
			stored = `[{"chain_id":1,"outcome":"pending"},{"chain_id":137,"outcome":"pending"}]`
		}
		id := seedChainsEnrichment(t, db, scanID, user, domain.EnrichmentStatusPending, stored)
		beforeRow, beforeScan := readEnrichment(t, db, id), readScan(t, db, scanID)

		res := Apply(db, nil, scanID, id, doneCmd(user, "t-new", chains...))
		if res.Outcome != wallettransition.OutcomeRejected || res.Status == nil || *res.Status != domain.EnrichmentStatusPending {
			t.Fatalf("%s: %+v, want rejected with the stored status PENDING", name, res)
		}
		if got := readEnrichment(t, db, id); !reflect.DeepEqual(got, beforeRow) {
			t.Fatalf("%s: enrichment row changed: %+v", name, got)
		}
		if got := readScan(t, db, scanID); !reflect.DeepEqual(got, beforeScan) {
			t.Fatalf("%s: scan row changed: %+v", name, got)
		}
	}
}

// Design §5.9 (Write): the update is scoped by status IN source_states. A RUNNING row with source PENDING is not
// updated; DONE on RUNNING is rejected and nothing is written, history columns included.
func TestApplyEnrichmentTransition_DoneUpdateIsScopedBySourceStates(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	scanID := seedScan(t, db, user, scan.StateSUCCESS)
	id := seedChainsEnrichment(t, db, scanID, user, domain.EnrichmentStatusRunning, openChains)
	beforeRow, beforeScan := readEnrichment(t, db, id), readScan(t, db, scanID)

	cmd := doneCmd(user, "t-new",
		domain.EnrichmentChain{ChainID: 1, Outcome: domain.EnrichmentOutcomeObserved, TransactionHash: "0xaaa"},
		domain.EnrichmentChain{ChainID: 137, Outcome: domain.EnrichmentOutcomeNotObserved})
	cmd.Result.PublicKey = "04abcd"
	res := Apply(db, nil, scanID, id, cmd)
	if res.Outcome != wallettransition.OutcomeRejected || res.Status == nil || *res.Status != domain.EnrichmentStatusRunning {
		t.Fatalf("result %+v", res)
	}
	if got := readEnrichment(t, db, id); !reflect.DeepEqual(got, beforeRow) {
		t.Fatalf("enrichment row changed: %+v", got)
	}
	if got := readScan(t, db, scanID); !reflect.DeepEqual(got, beforeScan) {
		t.Fatalf("history columns written: %+v", got)
	}
}

// Design §5.9 (Write): replaying the DONE transition id is already_applied and does not write again.
func TestApplyEnrichmentTransition_DoneReplayIsAlreadyApplied(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	scanID := seedScan(t, db, user, scan.StateSUCCESS)
	id := seedChainsEnrichment(t, db, scanID, user, domain.EnrichmentStatusPending, openChains)
	cmd := doneCmd(user, "t-done",
		domain.EnrichmentChain{ChainID: 1, Outcome: domain.EnrichmentOutcomeNotObserved},
		domain.EnrichmentChain{ChainID: 137, Outcome: domain.EnrichmentOutcomeNotObserved})
	if res := Apply(db, nil, scanID, id, cmd); res.Outcome != wallettransition.OutcomeApplied {
		t.Fatalf("first: %+v", res)
	}
	if res := Apply(db, nil, scanID, id, cmd); res.Outcome != wallettransition.OutcomeAlreadyApplied || res.Status == nil || *res.Status != domain.EnrichmentStatusDone {
		t.Fatalf("replay: %+v", res)
	}
}

// Design §5.9 (Unreadable stored chains): a stored row whose chains cannot be decoded, with a DONE command, gives
// rejected, logs at Error with the enrichment id and the decode error, and writes nothing: the scan_enrichments row and
// the history columns of scan_results are unchanged.
func TestApplyEnrichmentTransition_DoneWithUnreadableStoredChainsIsRejected(t *testing.T) {
	for _, stored := range []string{"not json", "", "null", `{"chain_id":1}`} {
		db := openDB(t)
		user := uuid.New()
		scanID := seedScan(t, db, user, scan.StateSUCCESS)
		id := seedChainsEnrichment(t, db, scanID, user, domain.EnrichmentStatusPending, stored)
		beforeRow, beforeScan := readEnrichment(t, db, id), readScan(t, db, scanID)

		var buf bytes.Buffer
		prev := log.Logger
		log.Logger = zerolog.New(&buf)
		cmd := doneCmd(user, "t-new", domain.EnrichmentChain{ChainID: 1, Outcome: domain.EnrichmentOutcomeNotObserved})
		cmd.Result.PublicKey = "04abcd"
		res := Apply(db, nil, scanID, id, cmd)
		log.Logger = prev

		if res.Outcome != wallettransition.OutcomeRejected || res.Status == nil || *res.Status != domain.EnrichmentStatusPending {
			t.Fatalf("stored %q: %+v, want rejected with the stored status PENDING", stored, res)
		}
		if got := readEnrichment(t, db, id); !reflect.DeepEqual(got, beforeRow) {
			t.Fatalf("stored %q: enrichment row changed: %+v", stored, got)
		}
		if got := readScan(t, db, scanID); !reflect.DeepEqual(got, beforeScan) {
			t.Fatalf("stored %q: history columns written: %+v", stored, got)
		}
		logged := buf.String()
		for _, want := range []string{`"level":"error"`, id.String(), "decode scan_enrichments.chains: invalid JSON array"} {
			if !strings.Contains(logged, want) {
				t.Fatalf("stored %q: log %q lacks %q", stored, logged, want)
			}
		}
	}
}

// Design §5.12: a DONE with another transition id on a terminal row is already_terminal, not rejected by the merge
// validation; the first merge, its chains and the history columns are kept. Also DONE applies directly from PENDING.
func TestApplyEnrichmentTransition_DuplicateDoneIsAlreadyTerminalAndKeepsFirstMerge(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	scanID := seedScan(t, db, user, scan.StateSUCCESS)
	id := seedChainsEnrichment(t, db, scanID, user, domain.EnrichmentStatusPending, openChains)

	first := doneCmd(user, "t-first",
		domain.EnrichmentChain{ChainID: 1, Outcome: domain.EnrichmentOutcomeObserved, TransactionHash: "0xaaa"},
		domain.EnrichmentChain{ChainID: 137, Outcome: domain.EnrichmentOutcomeNotObserved})
	first.Result.PublicKey, first.Result.TransactionHash, first.Result.ExposedNetwork = "04abcd", "0xaaa", "ethereum"
	first.Result.PublicKeyRecovery = "recovered"
	if res := Apply(db, nil, scanID, id, first); res.Outcome != wallettransition.OutcomeApplied {
		t.Fatalf("first: %+v", res)
	}
	beforeRow, beforeScan := readEnrichment(t, db, id), readScan(t, db, scanID)

	second := doneCmd(user, "t-second",
		domain.EnrichmentChain{ChainID: 1, Outcome: domain.EnrichmentOutcomeNotObserved},
		domain.EnrichmentChain{ChainID: 137, Outcome: domain.EnrichmentOutcomeObserved, TransactionHash: "0xbbb"})
	second.SourceStates = []string{domain.EnrichmentStatusPending, domain.EnrichmentStatusRunning}
	second.Result.PublicKey, second.Result.TransactionHash, second.Result.ExposedNetwork = "04ffff", "0xbbb", "polygon"
	second.Result.PublicKeyRecovery = "recovered"
	res := Apply(db, nil, scanID, id, second)
	if res.Outcome != wallettransition.OutcomeAlreadyTerminal || res.Status == nil || *res.Status != domain.EnrichmentStatusDone {
		t.Fatalf("duplicate: %+v", res)
	}
	if got := readEnrichment(t, db, id); !reflect.DeepEqual(got, beforeRow) {
		t.Fatalf("first merge not kept: %+v", got)
	}
	if got := readScan(t, db, scanID); !reflect.DeepEqual(got, beforeScan) {
		t.Fatalf("history columns changed: %+v", got)
	}
}

func errorCmd(user uuid.UUID, transitionID string, chains ...domain.EnrichmentChain) Command {
	c := pendingCmd(user, transitionID)
	c.TargetState, c.Error = domain.EnrichmentStatusError, "boom"
	c.SourceStates = []string{domain.EnrichmentStatusPending, domain.EnrichmentStatusRunning}
	c.Result = &EnrichmentTransitionResult{Chains: chains}
	return c
}

// CA4.4, CA4.8, design §5.9 (Chain merge): ERROR on PENDING or RUNNING replaces the named pending chains in place,
// turns the remaining pending chains into error without code, keeps not_observed and error chains with their code, and
// stores the cause and the transition id.
func TestApplyEnrichmentTransition_ErrorMergesAndFailsRemainingPending(t *testing.T) {
	stored := `[{"chain_id":1,"outcome":"pending"},{"chain_id":10,"outcome":"not_observed"},` +
		`{"chain_id":42,"outcome":"error","code":"nonce_unread"},{"chain_id":137,"outcome":"pending"}]`
	for _, source := range []string{domain.EnrichmentStatusPending, domain.EnrichmentStatusRunning} {
		db := openDB(t)
		user := uuid.New()
		scanID := seedScan(t, db, user, scan.StateSUCCESS)
		id := seedChainsEnrichment(t, db, scanID, user, source, stored)
		before := readScan(t, db, scanID)

		res := Apply(db, nil, scanID, id, errorCmd(user, "t-err", domain.EnrichmentChain{ChainID: 137, Outcome: domain.EnrichmentOutcomeError, Code: "rpc_unavailable"}))
		if res.Outcome != wallettransition.OutcomeApplied || res.Status == nil || *res.Status != domain.EnrichmentStatusError {
			t.Fatalf("from %s: %+v", source, res)
		}
		row := readEnrichment(t, db, id)
		chains, err := row.DecodeChains()
		want := []domain.EnrichmentChain{
			{ChainID: 1, Outcome: domain.EnrichmentOutcomeError},
			{ChainID: 10, Outcome: domain.EnrichmentOutcomeNotObserved},
			{ChainID: 42, Outcome: domain.EnrichmentOutcomeError, Code: "nonce_unread"},
			{ChainID: 137, Outcome: domain.EnrichmentOutcomeError, Code: "rpc_unavailable"},
		}
		if err != nil || !reflect.DeepEqual(chains, want) {
			t.Fatalf("from %s: chains %+v err %v, want %+v", source, chains, err, want)
		}
		if row.Status != domain.EnrichmentStatusError || row.Error != "boom" || row.TransitionID != "t-err" {
			t.Fatalf("from %s: row %+v", source, row)
		}
		// CA4.5: the history columns are not written on ERROR.
		if got := readScan(t, db, scanID); !reflect.DeepEqual(got, before) {
			t.Fatalf("from %s: scan row changed: %+v", source, got)
		}
	}
}

// CA4.4, design §5.9: a body chain that matches no stored pending chain is rejected with the stored status; the row and
// the scan are unchanged. An ERROR with an all-error body is valid.
func TestApplyEnrichmentTransition_ErrorRejectsUnmatchedBodyChainAndAcceptsAllError(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	scanID := seedScan(t, db, user, scan.StateSUCCESS)
	id := seedChainsEnrichment(t, db, scanID, user, domain.EnrichmentStatusRunning, openChains)
	beforeRow := readEnrichment(t, db, id)
	for name, c := range map[string]domain.EnrichmentChain{
		"not stored":       {ChainID: 5, Outcome: domain.EnrichmentOutcomeError},
		"not pending":      {ChainID: 10, Outcome: domain.EnrichmentOutcomeError},
		"already replaced": {ChainID: 1, Outcome: domain.EnrichmentOutcomeError},
	} {
		chains := []domain.EnrichmentChain{c}
		if name == "already replaced" {
			chains = []domain.EnrichmentChain{c, c}
		}
		res := Apply(db, nil, scanID, id, errorCmd(user, "t-bad", chains...))
		if res.Outcome != wallettransition.OutcomeRejected || res.Status == nil || *res.Status != domain.EnrichmentStatusRunning {
			t.Fatalf("%s: %+v", name, res)
		}
		if got := readEnrichment(t, db, id); !reflect.DeepEqual(got, beforeRow) {
			t.Fatalf("%s: row changed: %+v", name, got)
		}
	}
	res := Apply(db, nil, scanID, id, errorCmd(user, "t-ok",
		domain.EnrichmentChain{ChainID: 1, Outcome: domain.EnrichmentOutcomeError, Code: "rpc_unavailable"},
		domain.EnrichmentChain{ChainID: 137, Outcome: domain.EnrichmentOutcomeError, Code: "rpc_unavailable"}))
	if res.Outcome != wallettransition.OutcomeApplied {
		t.Fatalf("all-error ERROR: %+v", res)
	}
}

// CA4.4, design §5.9 and §5.12: a later command on an ERROR row is already_terminal, the same id is already_applied, and a
// soft-deleted row is rejected; nothing changes.
func TestApplyEnrichmentTransition_ErrorThenLaterCommands(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	scanID := seedScan(t, db, user, scan.StateSUCCESS)
	id := seedChainsEnrichment(t, db, scanID, user, domain.EnrichmentStatusPending, openChains)
	if res := Apply(db, nil, scanID, id, errorCmd(user, "t-err")); res.Outcome != wallettransition.OutcomeApplied {
		t.Fatalf("first: %+v", res)
	}
	beforeRow, beforeScan := readEnrichment(t, db, id), readScan(t, db, scanID)
	done := doneCmd(user, "t-other", domain.EnrichmentChain{ChainID: 1, Outcome: domain.EnrichmentOutcomeObserved})
	cmds := map[string]Command{"ERROR": errorCmd(user, "t-other"), "DONE": done, "RUNNING": runningCmd(user, "t-other")}
	for name, cmd := range cmds {
		res := Apply(db, nil, scanID, id, cmd)
		if res.Outcome != wallettransition.OutcomeAlreadyTerminal || res.Status == nil || *res.Status != domain.EnrichmentStatusError {
			t.Fatalf("%s: %+v", name, res)
		}
	}
	if res := Apply(db, nil, scanID, id, errorCmd(user, "t-err")); res.Outcome != wallettransition.OutcomeAlreadyApplied {
		t.Fatalf("replay: %+v", res)
	}
	if !reflect.DeepEqual(readEnrichment(t, db, id), beforeRow) || !reflect.DeepEqual(readScan(t, db, scanID), beforeScan) {
		t.Fatal("rows changed")
	}
	goneScan := seedScan(t, db, user, scan.StateSUCCESS)
	gone := seedChainsEnrichment(t, db, goneScan, user, domain.EnrichmentStatusPending, openChains)
	if err := db.Delete(&domain.ScanEnrichmentEntity{}, "enrichment_id = ?", gone).Error; err != nil {
		t.Fatal(err)
	}
	if res := Apply(db, nil, goneScan, gone, errorCmd(user, "t-gone")); res.Outcome != wallettransition.OutcomeRejected {
		t.Fatalf("soft-deleted: %+v", res)
	}
}

// Design §5.9 (Unreadable stored chains), OC-P43c: ERROR on a row whose chains cannot be decoded is rejected with the
// stored status, logs at Error, and leaves the scan_enrichments row unchanged.
func TestApplyEnrichmentTransition_ErrorWithUnreadableStoredChainsIsRejected(t *testing.T) {
	for _, stored := range []string{"not json", "", "null"} {
		db := openDB(t)
		user := uuid.New()
		scanID := seedScan(t, db, user, scan.StateSUCCESS)
		id := seedChainsEnrichment(t, db, scanID, user, domain.EnrichmentStatusRunning, stored)
		beforeRow, beforeScan := readEnrichment(t, db, id), readScan(t, db, scanID)

		var buf bytes.Buffer
		prev := log.Logger
		log.Logger = zerolog.New(&buf)
		res := Apply(db, nil, scanID, id, errorCmd(user, "t-new"))
		log.Logger = prev

		if res.Outcome != wallettransition.OutcomeRejected || res.Status == nil || *res.Status != domain.EnrichmentStatusRunning {
			t.Fatalf("stored %q: %+v", stored, res)
		}
		if !reflect.DeepEqual(readEnrichment(t, db, id), beforeRow) || !reflect.DeepEqual(readScan(t, db, scanID), beforeScan) {
			t.Fatalf("stored %q: rows changed", stored)
		}
		for _, want := range []string{`"level":"error"`, id.String(), "decode scan_enrichments.chains: invalid JSON array"} {
			if !strings.Contains(buf.String(), want) {
				t.Fatalf("stored %q: log %q lacks %q", stored, buf.String(), want)
			}
		}
	}
}

// CA4.4, CA4.8, design §5.8 (body table): ERROR without result on an existing row (the Discovery abandon) applies; every
// pending chain becomes error without code and settled chains are kept.
func TestApplyEnrichmentTransition_ErrorWithoutResultFailsPendingChains(t *testing.T) {
	stored := `[{"chain_id":1,"outcome":"pending"},{"chain_id":10,"outcome":"not_observed"},` +
		`{"chain_id":42,"outcome":"error","code":"nonce_unread"}]`
	for _, source := range []string{domain.EnrichmentStatusPending, domain.EnrichmentStatusRunning} {
		db := openDB(t)
		user := uuid.New()
		scanID := seedScan(t, db, user, scan.StateSUCCESS)
		id := seedChainsEnrichment(t, db, scanID, user, source, stored)
		cmd := errorCmd(user, "t-abandon")
		cmd.Result = nil

		res := Apply(db, nil, scanID, id, cmd)
		if res.Outcome != wallettransition.OutcomeApplied || res.Status == nil || *res.Status != domain.EnrichmentStatusError {
			t.Fatalf("from %s: %+v", source, res)
		}
		row := readEnrichment(t, db, id)
		chains, err := row.DecodeChains()
		want := []domain.EnrichmentChain{
			{ChainID: 1, Outcome: domain.EnrichmentOutcomeError},
			{ChainID: 10, Outcome: domain.EnrichmentOutcomeNotObserved},
			{ChainID: 42, Outcome: domain.EnrichmentOutcomeError, Code: "nonce_unread"},
		}
		if err != nil || !reflect.DeepEqual(chains, want) || row.Error != "boom" || row.TransitionID != "t-abandon" {
			t.Fatalf("from %s: row %+v chains %+v err %v", source, row, chains, err)
		}
	}
}

// scanUsageKindEnrichment is the ledger kind of an ordered enrichment (design §5.21 rule 1).
const scanUsageKindEnrichment domain.ScanUsageKind = "enrichment"

func seedLedgerRow(t *testing.T, db *gorm.DB, user, id uuid.UUID, kind domain.ScanUsageKind) {
	t.Helper()
	if err := db.Create(&domain.ScanUsageEventEntity{UserID: user, ScanID: id, ScanKind: kind}).Error; err != nil {
		t.Fatal(err)
	}
}

func ledgerRows(t *testing.T, db *gorm.DB, id uuid.UUID) int64 {
	t.Helper()
	var n int64
	if err := db.Model(&domain.ScanUsageEventEntity{}).Where("scan_id = ?", id).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

// seedOrdered seeds a SUCCESS scan with its own ledger row and a PENDING deployer enrichment with two pending chains.
// withCredit adds the ledger row of the enrichment.
func seedOrdered(t *testing.T, db *gorm.DB, user uuid.UUID, withCredit bool) (scanID, enrichmentID uuid.UUID) {
	t.Helper()
	scanID = seedScan(t, db, user, scan.StateSUCCESS)
	seedLedgerRow(t, db, user, scanID, domain.ScanUsageKindWallet)
	enrichmentID = uuid.New()
	row := domain.ScanEnrichmentEntity{
		EnrichmentID: enrichmentID, ScanID: scanID, Family: domain.EnrichmentFamilyDeployer, UserID: user,
		Status: domain.EnrichmentStatusPending, TransitionID: "t-seed",
		Chains: `[{"chain_id":1,"outcome":"pending"},{"chain_id":10,"outcome":"pending"}]`,
	}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	if withCredit {
		seedLedgerRow(t, db, user, enrichmentID, scanUsageKindEnrichment)
	}
	return scanID, enrichmentID
}

func deployerDone(user uuid.UUID, transitionID string) Command {
	c := doneCmd(user, transitionID,
		domain.EnrichmentChain{ChainID: 1, Outcome: domain.EnrichmentOutcomeObserved, TransactionHash: "0xaaa", Deployer: "0xdep"},
		domain.EnrichmentChain{ChainID: 10, Outcome: domain.EnrichmentOutcomeError, Code: "rpc_unavailable"})
	c.Family, c.QuotaAction = domain.EnrichmentFamilyDeployer, wallettransition.QuotaKeep
	c.Result.PublicKeyRecovery = ""
	return c
}

func deployerError(user uuid.UUID, transitionID string, withResult bool) Command {
	c := errorCmd(user, transitionID,
		domain.EnrichmentChain{ChainID: 1, Outcome: domain.EnrichmentOutcomeError, Code: "rpc_unavailable"},
		domain.EnrichmentChain{ChainID: 10, Outcome: domain.EnrichmentOutcomeError, Code: "rpc_unavailable"})
	c.Family, c.QuotaAction = domain.EnrichmentFamilyDeployer, wallettransition.QuotaRelease
	if !withResult {
		c.Result = nil
	}
	return c
}

// CA5.7, design §5.21 rules 4 and 5: DONE with keep leaves the ledger row of the enrichment in place.
func TestApplyEnrichmentTransition_DoneKeepsCredit(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	scanID, id := seedOrdered(t, db, user, true)

	res := Apply(db, repository.NewScanUsageLedgerRepository(db), scanID, id, deployerDone(user, "t-done"))
	if res.Outcome != wallettransition.OutcomeApplied || res.Status == nil || *res.Status != domain.EnrichmentStatusDone {
		t.Fatalf("result %+v", res)
	}
	if n := ledgerRows(t, db, id); n != 1 {
		t.Fatalf("enrichment ledger rows = %d, want 1", n)
	}
}

// CA5.8, CA3.6, design §5.21 rules 1 and 5: ERROR with release, with a result or as the abandon, deletes the ledger row of
// the enrichment and never touches the ledger row of the scan.
func TestApplyEnrichmentTransition_ErrorReleasesOnlyEnrichmentCredit(t *testing.T) {
	for name, withResult := range map[string]bool{"with result": true, "abandon without result": false} {
		db := openDB(t)
		user := uuid.New()
		scanID, id := seedOrdered(t, db, user, true)

		res := Apply(db, repository.NewScanUsageLedgerRepository(db), scanID, id, deployerError(user, "t-err", withResult))
		if res.Outcome != wallettransition.OutcomeApplied || res.Status == nil || *res.Status != domain.EnrichmentStatusError {
			t.Fatalf("%s: result %+v", name, res)
		}
		if n := ledgerRows(t, db, id); n != 0 {
			t.Fatalf("%s: enrichment ledger rows = %d, want 0", name, n)
		}
		if n := ledgerRows(t, db, scanID); n != 1 {
			t.Fatalf("%s: scan ledger rows = %d, want 1", name, n)
		}
	}
}

// Design §5.21 rule 4: keep without a ledger row, and keep or release without a ledger, are retryable and write nothing.
func TestApplyEnrichmentTransition_KeepWithoutLedgerRow(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	scanID, id := seedOrdered(t, db, user, false)
	res := Apply(db, repository.NewScanUsageLedgerRepository(db), scanID, id, deployerDone(user, "t-keep"))
	if res.Outcome != wallettransition.OutcomeRetryable {
		t.Fatalf("keep without row: %+v", res)
	}
	if row := readEnrichment(t, db, id); row.Status != domain.EnrichmentStatusPending || row.TransitionID != "t-seed" {
		t.Fatalf("keep without row wrote: %+v", row)
	}

	for name, cmd := range map[string]Command{"nil ledger keep": deployerDone(user, "t-k"), "nil ledger release": deployerError(user, "t-r", true)} {
		db := openDB(t)
		scanID, id := seedOrdered(t, db, user, true)
		if res := Apply(db, nil, scanID, id, cmd); res.Outcome != wallettransition.OutcomeRetryable {
			t.Fatalf("%s: %+v", name, res)
		}
		if row := readEnrichment(t, db, id); row.Status != domain.EnrichmentStatusPending || ledgerRows(t, db, id) != 1 {
			t.Fatalf("%s wrote: %+v", name, row)
		}
	}
}

// Design §5.21 rule 5: a redelivered ERROR (already_applied) and an ERROR after DONE (already_terminal) move no credit.
func TestApplyEnrichmentTransition_QuotaOnlyWhenApplied(t *testing.T) {
	db := openDB(t)
	user := uuid.New()
	scanID, id := seedOrdered(t, db, user, true)
	ledger := repository.NewScanUsageLedgerRepository(db)

	if res := Apply(db, ledger, scanID, id, deployerError(user, "t-err", true)); res.Outcome != wallettransition.OutcomeApplied {
		t.Fatalf("first ERROR: %+v", res)
	}
	seedLedgerRow(t, db, user, id, scanUsageKindEnrichment)
	if res := Apply(db, ledger, scanID, id, deployerError(user, "t-err", true)); res.Outcome != wallettransition.OutcomeAlreadyApplied {
		t.Fatalf("redelivered ERROR: %+v", res)
	}
	if n := ledgerRows(t, db, id); n != 1 {
		t.Fatalf("already_applied moved credit: rows = %d", n)
	}

	db = openDB(t)
	scanID, id = seedOrdered(t, db, user, true)
	ledger = repository.NewScanUsageLedgerRepository(db)
	if res := Apply(db, ledger, scanID, id, deployerDone(user, "t-done")); res.Outcome != wallettransition.OutcomeApplied {
		t.Fatalf("DONE: %+v", res)
	}
	if res := Apply(db, ledger, scanID, id, deployerError(user, "t-late", false)); res.Outcome != wallettransition.OutcomeAlreadyTerminal {
		t.Fatalf("ERROR after DONE: %+v", res)
	}
	if n := ledgerRows(t, db, id); n != 1 {
		t.Fatalf("already_terminal moved credit: rows = %d", n)
	}
}

// openRelatedDB is openDB with the scan_related_addresses table.
func openRelatedDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := openDB(t)
	if err := db.AutoMigrate(&domain.ScanRelatedAddressEntity{}); err != nil {
		t.Fatal(err)
	}
	return db
}

const deployerOpenChains = `[{"chain_id":1,"outcome":"pending"},{"chain_id":10,"outcome":"pending"},{"chain_id":137,"outcome":"pending"}]`

// seedDeployerRow seeds a SUCCESS scan with its ledger row and a PENDING deployer enrichment over three pending chains,
// plus the ledger row of the enrichment.
func seedDeployerRow(t *testing.T, db *gorm.DB, user uuid.UUID) (scanID, enrichmentID uuid.UUID) {
	t.Helper()
	scanID = seedScan(t, db, user, scan.StateSUCCESS)
	seedLedgerRow(t, db, user, scanID, domain.ScanUsageKindWallet)
	enrichmentID = uuid.New()
	row := domain.ScanEnrichmentEntity{
		EnrichmentID: enrichmentID, ScanID: scanID, Family: domain.EnrichmentFamilyDeployer, UserID: user,
		Status: domain.EnrichmentStatusPending, TransitionID: "t-seed", Chains: deployerOpenChains,
	}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	seedLedgerRow(t, db, user, enrichmentID, scanUsageKindEnrichment)
	return scanID, enrichmentID
}

// deployerDoneWithRelated is a DONE with two observed chains (one with a creation hash) and one not_observed chain,
// and a related address (mixed case) for each observed chain.
func deployerDoneWithRelated(user uuid.UUID, transitionID string) Command {
	c := doneCmd(user, transitionID,
		domain.EnrichmentChain{ChainID: 1, Outcome: domain.EnrichmentOutcomeObserved, Deployer: "0xAbCd000000000000000000000000000000000001", CreationTxHash: "0xcreation1"},
		domain.EnrichmentChain{ChainID: 10, Outcome: domain.EnrichmentOutcomeObserved, Deployer: "0xAbCd000000000000000000000000000000000002"},
		domain.EnrichmentChain{ChainID: 137, Outcome: domain.EnrichmentOutcomeNotObserved})
	c.Family, c.QuotaAction = domain.EnrichmentFamilyDeployer, wallettransition.QuotaKeep
	c.Result.PublicKeyRecovery = ""
	c.Result.RelatedAddresses = []addressv1.Related{
		{Role: addressv1.RelatedRoleDeployer, ChainID: 1, Address: "0xAbCd000000000000000000000000000000000001"},
		{Role: addressv1.RelatedRoleDeployer, ChainID: 10, Address: "0xAbCd000000000000000000000000000000000002"},
	}
	return c
}

func relatedRows(t *testing.T, db *gorm.DB, scanID uuid.UUID, role string) []domain.ScanRelatedAddressEntity {
	t.Helper()
	var rows []domain.ScanRelatedAddressEntity
	if err := db.Unscoped().Where("scan_id = ? AND role = ?", scanID, role).Order("chain_id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

// CA3.2, CA3.5, design §5.23 rule 1: a deployer DONE inserts one deployer row per related address, with the enrichment id,
// the lowercased address and the creation hash of the stored chain (empty when absent); delegation_target rows are unchanged;
// a redelivered DONE inserts nothing more.
func TestApplyEnrichmentTransition_DeployerDoneInsertsRelated(t *testing.T) {
	db := openRelatedDB(t)
	user := uuid.New()
	scanID, id := seedDeployerRow(t, db, user)
	deleg := domain.ScanRelatedAddressEntity{ScanID: scanID, ChainID: 1, Role: "delegation_target", Address: "0xde1e"}
	if err := db.Create(&deleg).Error; err != nil {
		t.Fatal(err)
	}
	ledger := repository.NewScanUsageLedgerRepository(db)

	if res := Apply(db, ledger, scanID, id, deployerDoneWithRelated(user, "t-done")); res.Outcome != wallettransition.OutcomeApplied {
		t.Fatalf("DONE: %+v", res)
	}
	rows := relatedRows(t, db, scanID, "deployer")
	if len(rows) != 2 {
		t.Fatalf("deployer rows = %d, want 2: %+v", len(rows), rows)
	}
	want := []struct {
		chain int64
		addr  string
		hash  string
	}{
		{1, "0xabcd000000000000000000000000000000000001", "0xcreation1"},
		{10, "0xabcd000000000000000000000000000000000002", ""},
	}
	for i, w := range want {
		r := rows[i]
		if r.ChainID != w.chain || r.Address != w.addr || r.CreationTxHash != w.hash {
			t.Errorf("row %d = %+v, want chain %d address %s hash %q", i, r, w.chain, w.addr, w.hash)
		}
		if r.EnrichmentID == nil || *r.EnrichmentID != id {
			t.Errorf("row %d enrichment_id = %v, want %s", i, r.EnrichmentID, id)
		}
	}
	if d := relatedRows(t, db, scanID, "delegation_target"); len(d) != 1 || d[0].Address != "0xde1e" || d[0].EnrichmentID != nil {
		t.Fatalf("delegation_target rows changed: %+v", d)
	}

	if res := Apply(db, ledger, scanID, id, deployerDoneWithRelated(user, "t-done")); res.Outcome != wallettransition.OutcomeAlreadyApplied {
		t.Fatalf("redelivered DONE: %+v", res)
	}
	if n := len(relatedRows(t, db, scanID, "deployer")); n != 2 {
		t.Fatalf("redelivered DONE changed deployer rows: %d", n)
	}
}

// CA5.6, ET6, design §5.23 rule 2: a deployer DONE that inserts its related rows leaves the scan_results row identical,
// updated_at included.
func TestApplyEnrichmentTransition_DeployerNeverWritesQualification(t *testing.T) {
	db := openRelatedDB(t)
	user := uuid.New()
	scanID, id := seedDeployerRow(t, db, user)
	if err := db.Model(&domain.ScanResultEntity{}).Where("id = ?", scanID).Updates(map[string]any{
		"account_type": "contract", "chains": `[{"chain_id":1,"qualification":"contract"}]`, "unobserved_chain_ids": "[10]",
		"anomalies": "[]", "risk_score": 0.5, "key_exposed": true, "error": "kept", "transition_id": "t-wallet",
	}).Error; err != nil {
		t.Fatal(err)
	}
	before := readScan(t, db, scanID)

	if res := Apply(db, repository.NewScanUsageLedgerRepository(db), scanID, id, deployerDoneWithRelated(user, "t-done")); res.Outcome != wallettransition.OutcomeApplied {
		t.Fatalf("DONE: %+v", res)
	}
	if n := len(relatedRows(t, db, scanID, "deployer")); n != 2 {
		t.Fatalf("deployer rows = %d, want 2", n)
	}
	if after := readScan(t, db, scanID); !reflect.DeepEqual(before, after) {
		t.Fatalf("scan_results row changed:\nbefore %+v\nafter  %+v", before, after)
	}
}

// Design §5.23 rule 2: ERROR, RUNNING and a rejected DONE insert no related row.
func TestApplyEnrichmentTransition_DeployerNonDoneInsertsNoRelated(t *testing.T) {
	related := []addressv1.Related{{Role: addressv1.RelatedRoleDeployer, ChainID: 1, Address: "0xAbCd000000000000000000000000000000000001"}}
	cases := map[string]func(user uuid.UUID) Command{
		"error with result": func(u uuid.UUID) Command {
			c := deployerError(u, "t-x", true)
			c.Result.RelatedAddresses = related
			return c
		},
		"running": func(u uuid.UUID) Command {
			c := runningCmd(u, "t-x")
			c.Family = domain.EnrichmentFamilyDeployer
			c.Result = &EnrichmentTransitionResult{Chains: []domain.EnrichmentChain{{ChainID: 1, Outcome: domain.EnrichmentOutcomePending}}, RelatedAddresses: related}
			return c
		},
		"rejected done without observation": func(u uuid.UUID) Command {
			c := deployerDoneWithRelated(u, "t-x")
			c.Result.Chains = []domain.EnrichmentChain{{ChainID: 1, Outcome: domain.EnrichmentOutcomeError, Code: "rpc_unavailable"}}
			c.Result.RelatedAddresses = related
			return c
		},
		"rejected done unmatched chain": func(u uuid.UUID) Command {
			c := deployerDoneWithRelated(u, "t-x")
			c.Result.Chains = []domain.EnrichmentChain{{ChainID: 8453, Outcome: domain.EnrichmentOutcomeObserved}}
			return c
		},
	}
	for name, build := range cases {
		db := openRelatedDB(t)
		user := uuid.New()
		scanID, id := seedDeployerRow(t, db, user)
		Apply(db, repository.NewScanUsageLedgerRepository(db), scanID, id, build(user))
		if n := len(relatedRows(t, db, scanID, "deployer")); n != 0 {
			t.Errorf("%s: deployer rows = %d, want 0", name, n)
		}
	}

	// A DONE of another user is rejected by the scan check.
	db := openRelatedDB(t)
	scanID, id := seedDeployerRow(t, db, uuid.New())
	if res := Apply(db, nil, scanID, id, deployerDoneWithRelated(uuid.New(), "t-x")); res.Outcome != wallettransition.OutcomeRejected {
		t.Fatalf("foreign user: %+v", res)
	}
	if n := len(relatedRows(t, db, scanID, "deployer")); n != 0 {
		t.Errorf("foreign user: deployer rows = %d, want 0", n)
	}
}

// Design §5.23 rule 3: an insert error (the related table is missing) aborts the transaction: retryable_error, the
// enrichment row and its credit unchanged.
func TestApplyEnrichmentTransition_DeployerInsertErrorIsRetryableAndWritesNothing(t *testing.T) {
	db := openDB(t) // no scan_related_addresses table: the insert fails
	user := uuid.New()
	scanID, id := seedDeployerRow(t, db, user)

	res := Apply(db, repository.NewScanUsageLedgerRepository(db), scanID, id, deployerDoneWithRelated(user, "t-done"))
	if res.Outcome != wallettransition.OutcomeRetryable {
		t.Fatalf("result %+v, want retryable", res)
	}
	if row := readEnrichment(t, db, id); row.Status != domain.EnrichmentStatusPending || row.TransitionID != "t-seed" || row.Chains != deployerOpenChains {
		t.Fatalf("enrichment written: %+v", row)
	}
	if n := ledgerRows(t, db, id); n != 1 {
		t.Fatalf("enrichment ledger rows = %d, want 1", n)
	}
}
