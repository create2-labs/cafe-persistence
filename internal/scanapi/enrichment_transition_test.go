package scanapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cafe-persistence/internal/config"
	"cafe-persistence/internal/domain"
	"cafe-persistence/internal/repository"
	"cafe-persistence/internal/scanroutes"
	"cafe-persistence/pkg/scan"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func startEnrichmentAPI(t *testing.T, db *gorm.DB) *httptest.Server {
	t.Helper()
	h := NewHandler(
		newMemoryPendingRepo(),
		repository.NewScanResultRepository(db),
		repository.NewTLSScanResultRepository(db),
		repository.NewScanUsageLedgerRepository(db),
		nil,
		&config.ChainConfig{},
	)
	if db != nil {
		h.EnableWalletTransition(db)
	}
	return httptest.NewServer(authedRoutes(h))
}

func enrichmentURL(base, scanID, enrichmentID string) string {
	url := base + scanroutes.V1Base + scanroutes.WalletScanEnrichmentTransition
	url = strings.Replace(url, "{scan_id}", scanID, 1)
	return strings.Replace(url, "{enrichment_id}", enrichmentID, 1)
}

func seedSuccessScan(t *testing.T, db *gorm.DB, user uuid.UUID, status string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if err := db.Create(&domain.ScanResultEntity{ID: id, UserID: user, Address: transitionAddr, Status: status}).Error; err != nil {
		t.Fatal(err)
	}
	return id
}

func pendingChains() []map[string]any {
	return []map[string]any{{"chain_id": 1, "outcome": "pending"}, {"chain_id": 10, "outcome": "not_observed"}}
}

// pendingEnrichmentBody is a valid creation body; mutate edits it per case.
func pendingEnrichmentBody(id string, user uuid.UUID, mutate func(map[string]any)) map[string]any {
	b := map[string]any{
		"transition_id": id,
		"user_id":       user.String(),
		"family":        "history",
		"source_states": []string{"PENDING"},
		"target_state":  "PENDING",
		"quota_action":  "none",
		"result":        map[string]any{"chains": pendingChains()},
	}
	if mutate != nil {
		mutate(b)
	}
	return b
}

func postRaw(t *testing.T, url string, header uuid.UUID, raw []byte) (int, map[string]any) {
	t.Helper()
	resp := doAuthRequest(t, http.MethodPost, url, header, raw)
	defer func() { _ = resp.Body.Close() }()
	var got map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp.StatusCode, got
}

func postEnrichment(t *testing.T, url string, header uuid.UUID, body any) (int, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return postRaw(t, url, header, raw)
}

func assertEnrichmentOutcome(t *testing.T, label string, code int, got map[string]any, outcome, status string) {
	t.Helper()
	if code != http.StatusOK || got["outcome"] != outcome {
		t.Fatalf("%s: status %d body %#v, want outcome %s", label, code, got, outcome)
	}
	if _, has := got["projection_ready"]; has {
		t.Fatalf("%s: projection_ready must be absent: %#v", label, got)
	}
	if _, has := got["ready_published"]; has {
		t.Fatalf("%s: ready_published must be absent: %#v", label, got)
	}
	raw, present := got["status"]
	if status == "" && present || status != "" && raw != status {
		t.Fatalf("%s: status %#v, want %q", label, raw, status)
	}
}

func enrichmentRows(t *testing.T, db *gorm.DB, scanID uuid.UUID) []domain.ScanEnrichmentEntity {
	t.Helper()
	var rows []domain.ScanEnrichmentEntity
	if err := db.Unscoped().Where("scan_id = ?", scanID).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

// CA4.1 (record), design §5.8: a valid PENDING command creates the row with the chains in body order.
func TestApplyEnrichmentTransition_ProtocolAndRejections(t *testing.T) {
	db := setupScanAPITestDB(t)
	ts := startEnrichmentAPI(t, db)
	defer ts.Close()
	user := uuid.New()
	scanID := seedSuccessScan(t, db, user, scan.StateSUCCESS)
	enrichmentID := uuid.New()
	url := enrichmentURL(ts.URL, scanID.String(), enrichmentID.String())

	// CA4.1: created, stored status PENDING, chains in body order.
	code, got := postEnrichment(t, url, user, pendingEnrichmentBody("t-ok", user, nil))
	assertEnrichmentOutcome(t, "valid pending", code, got, "applied", "PENDING")
	rows := enrichmentRows(t, db, scanID)
	if len(rows) != 1 || rows[0].EnrichmentID != enrichmentID || rows[0].Status != "PENDING" || rows[0].TransitionID != "t-ok" {
		t.Fatalf("rows %+v", rows)
	}
	chains, err := rows[0].DecodeChains()
	if err != nil || len(chains) != 2 || chains[0].ChainID != 1 || chains[0].Outcome != "pending" || chains[1].ChainID != 10 {
		t.Fatalf("chains %+v err %v", chains, err)
	}

	// Protocol errors are HTTP 400 without an outcome.
	valid, err := json.Marshal(pendingEnrichmentBody("t-p", user, nil))
	if err != nil {
		t.Fatal(err)
	}
	withUnknown := pendingEnrichmentBody("t-p", user, func(b map[string]any) { b["extra"] = 1 })
	withUnknownResult := pendingEnrichmentBody("t-p", user, func(b map[string]any) { b["result"].(map[string]any)["extra"] = 1 })
	rawUnknown, _ := json.Marshal(withUnknown)
	rawUnknownResult, _ := json.Marshal(withUnknownResult)
	other := uuid.NewString()
	protocol := map[string]struct {
		url    string
		header string
		body   []byte
	}{
		"missing X-User-Id":     {url, "", valid},
		"invalid X-User-Id":     {url, "not-a-uuid", valid},
		"scan_id not a UUID":    {enrichmentURL(ts.URL, "nope", other), user.String(), valid},
		"enrichment_id no UUID": {enrichmentURL(ts.URL, other, "nope"), user.String(), valid},
		"unreadable JSON":       {url, user.String(), []byte("{")},
		"unknown field":         {url, user.String(), rawUnknown},
		"unknown result field":  {url, user.String(), rawUnknownResult},
	}
	for name, c := range protocol {
		req, err := http.NewRequest(http.MethodPost, c.url, bytes.NewReader(c.body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(headerAuthorization, "Bearer "+testServiceToken)
		req.Header.Set("Content-Type", "application/json")
		if c.header != "" {
			req.Header.Set(headerUserID, c.header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		decodeErr := json.NewDecoder(resp.Body).Decode(&body)
		_ = resp.Body.Close()
		if decodeErr != nil || resp.StatusCode != http.StatusBadRequest || body["error"] == nil {
			t.Fatalf("%s: status %d body %#v err %v", name, resp.StatusCode, body, decodeErr)
		}
		if _, has := body["outcome"]; has {
			t.Fatalf("%s: protocol error carries an outcome: %#v", name, body)
		}
	}

	// Rejections: HTTP 200 rejected, no row written (table of design §5.8; OP-5.13 for the three empty chains).
	chain := func(m map[string]any) []map[string]any { return []map[string]any{m} }
	setChains := func(c any) func(map[string]any) {
		return func(b map[string]any) { b["result"] = map[string]any{"chains": c} }
	}
	cases := map[string]func(map[string]any){
		"blank transition_id":         func(b map[string]any) { b["transition_id"] = "  " },
		"body user differs":           func(b map[string]any) { b["user_id"] = uuid.NewString() },
		"nil user":                    func(b map[string]any) { b["user_id"] = uuid.Nil.String() },
		"unknown family x":            func(b map[string]any) { b["family"] = "x" },
		"unknown target":              func(b map[string]any) { b["target_state"] = "SUCCESS" },
		"two sources for PENDING":     func(b map[string]any) { b["source_states"] = []string{"PENDING", "RUNNING"} },
		"empty sources":               func(b map[string]any) { b["source_states"] = []string{} },
		"quota keep":                  func(b map[string]any) { b["quota_action"] = "keep" },
		"quota release":               func(b map[string]any) { b["quota_action"] = "release" },
		"error text on PENDING":       func(b map[string]any) { b["error"] = "boom" },
		"result absent":               func(b map[string]any) { delete(b, "result") },
		"result without chains":       func(b map[string]any) { b["result"] = map[string]any{} },
		"chains null":                 setChains(nil),
		"chains empty":                setChains([]map[string]any{}),
		"chain_id zero":               setChains(chain(map[string]any{"chain_id": 0, "outcome": "pending"})),
		"duplicate chain_id":          setChains([]map[string]any{{"chain_id": 1, "outcome": "pending"}, {"chain_id": 1, "outcome": "pending"}}),
		"no pending chain":            setChains(chain(map[string]any{"chain_id": 1, "outcome": "not_observed"})),
		"observed outcome on PENDING": setChains([]map[string]any{{"chain_id": 1, "outcome": "pending"}, {"chain_id": 10, "outcome": "observed"}}),
		"error chain without code":    setChains([]map[string]any{{"chain_id": 1, "outcome": "pending"}, {"chain_id": 10, "outcome": "error"}}),
		"code on a pending chain":     setChains(chain(map[string]any{"chain_id": 1, "outcome": "pending", "code": "x"})),
		"hash on a pending chain":     setChains(chain(map[string]any{"chain_id": 1, "outcome": "pending", "transaction_hash": "0x01"})),
		"recovery field on PENDING": func(b map[string]any) {
			b["result"].(map[string]any)["public_key_recovery"] = "unresolved"
		},
	}
	for name, mutate := range cases {
		id := uuid.New()
		code, got := postEnrichment(t, enrichmentURL(ts.URL, scanID.String(), id.String()), user, pendingEnrichmentBody("t-r", user, mutate))
		assertEnrichmentOutcome(t, name, code, got, "rejected", "")
		if n := len(enrichmentRows(t, db, scanID)); n != 1 {
			t.Fatalf("%s: wrote a row (%d rows)", name, n)
		}
	}

	// The scan check: not SUCCESS, owned by another user, or unknown.
	failed := seedSuccessScan(t, db, user, scan.StateFAILED)
	foreign := seedSuccessScan(t, db, uuid.New(), scan.StateSUCCESS)
	for name, id := range map[string]uuid.UUID{"scan not SUCCESS": failed, "scan of another user": foreign, "unknown scan": uuid.New()} {
		code, got := postEnrichment(t, enrichmentURL(ts.URL, id.String(), uuid.NewString()), user, pendingEnrichmentBody("t-s", user, nil))
		assertEnrichmentOutcome(t, name, code, got, "rejected", "")
		if n := len(enrichmentRows(t, db, id)); n != 0 {
			t.Fatalf("%s: wrote a row", name)
		}
	}
}

func TestApplyEnrichmentTransition_RetryableWithoutDatabase(t *testing.T) {
	ts := startEnrichmentAPI(t, nil)
	defer ts.Close()
	user := uuid.New()
	code, got := postEnrichment(t, enrichmentURL(ts.URL, uuid.NewString(), uuid.NewString()), user, pendingEnrichmentBody("t-n", user, nil))
	assertEnrichmentOutcome(t, "no database", code, got, "retryable_error", "")
}

// CA4.1, design §5.8 (Existing enrichment): duplicates and out-of-order commands never write on an existing row.
func TestApplyEnrichmentTransition_OutOfOrderAndDuplicates(t *testing.T) {
	db := setupScanAPITestDB(t)
	ts := startEnrichmentAPI(t, db)
	defer ts.Close()
	user := uuid.New()
	scanID := seedSuccessScan(t, db, user, scan.StateSUCCESS)
	enrichmentID := uuid.New()
	url := enrichmentURL(ts.URL, scanID.String(), enrichmentID.String())

	code, got := postEnrichment(t, url, user, pendingEnrichmentBody("t-1", user, nil))
	assertEnrichmentOutcome(t, "first", code, got, "applied", "PENDING")

	// Redelivery with the same transition_id.
	code, got = postEnrichment(t, url, user, pendingEnrichmentBody("t-1", user, nil))
	assertEnrichmentOutcome(t, "redelivery", code, got, "already_applied", "PENDING")

	// Another transition_id for the same PENDING record is a defect: rejected, stored status reported.
	code, got = postEnrichment(t, url, user, pendingEnrichmentBody("t-2", user, nil))
	assertEnrichmentOutcome(t, "second id", code, got, "rejected", "PENDING")

	// OC-P43a: RUNNING on the PENDING row applies; a replay, another id, and a late PENDING are classified.
	running := func(id string) map[string]any {
		return pendingEnrichmentBody(id, user, func(b map[string]any) { b["target_state"] = "RUNNING"; delete(b, "result") })
	}
	code, got = postEnrichment(t, url, user, running("t-3"))
	assertEnrichmentOutcome(t, "running on existing", code, got, "applied", "RUNNING")
	code, got = postEnrichment(t, url, user, running("t-3"))
	assertEnrichmentOutcome(t, "running replay", code, got, "already_applied", "RUNNING")
	code, got = postEnrichment(t, url, user, running("t-3b"))
	assertEnrichmentOutcome(t, "running again", code, got, "already_running", "RUNNING")

	// A (scan_id, family) conflict under another enrichment_id is rejected and writes nothing.
	code, got = postEnrichment(t, enrichmentURL(ts.URL, scanID.String(), uuid.NewString()), user, pendingEnrichmentBody("t-4", user, nil))
	assertEnrichmentOutcome(t, "family conflict", code, got, "rejected", "")

	// A row of another scan or user under the same enrichment_id is rejected.
	otherScan := seedSuccessScan(t, db, user, scan.StateSUCCESS)
	code, got = postEnrichment(t, enrichmentURL(ts.URL, otherScan.String(), enrichmentID.String()), user, pendingEnrichmentBody("t-1", user, nil))
	assertEnrichmentOutcome(t, "foreign enrichment_id", code, got, "rejected", "RUNNING")

	for status, outcome := range map[string]string{"RUNNING": "already_running", "DONE": "already_terminal", "ERROR": "already_terminal"} {
		sid := seedSuccessScan(t, db, user, scan.StateSUCCESS)
		row := domain.ScanEnrichmentEntity{
			EnrichmentID: uuid.New(), ScanID: sid, UserID: user, Family: "history", Status: status,
			Chains: `[{"chain_id":1,"outcome":"not_observed"}]`, TransitionID: "t-seed",
		}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		code, got = postEnrichment(t, enrichmentURL(ts.URL, sid.String(), row.EnrichmentID.String()), user, pendingEnrichmentBody("t-late", user, nil))
		assertEnrichmentOutcome(t, "late pending on "+status, code, got, outcome, status)
		var after domain.ScanEnrichmentEntity
		if err := db.Where("enrichment_id = ?", row.EnrichmentID).First(&after).Error; err != nil {
			t.Fatal(err)
		}
		if after.Status != status || after.Chains != row.Chains || after.TransitionID != "t-seed" {
			t.Fatalf("late pending wrote on %s row: %+v", status, after)
		}
	}
	if n := len(enrichmentRows(t, db, scanID)); n != 1 {
		t.Fatalf("scan has %d enrichment rows, want 1", n)
	}
}

func doneRecovery(extra map[string]any) map[string]any {
	r := map[string]any{
		"chains":              []map[string]any{{"chain_id": 1, "outcome": "observed", "transaction_hash": "0x01"}, {"chain_id": 10, "outcome": "not_observed"}},
		"public_key_recovery": "recovered", "public_key": "04ab", "transaction_hash": "0x01", "exposed_network": "ethereum",
	}
	for k, v := range extra {
		if v == nil {
			delete(r, k)
		} else {
			r[k] = v
		}
	}
	return r
}

func errorChains() []map[string]any {
	return []map[string]any{{"chain_id": 1, "outcome": "error", "code": "nonce_unread"}}
}

// terminalBody builds a valid DONE (recovered) or ERROR body; mutate edits it per case.
func terminalBody(target string, user uuid.UUID, mutate func(map[string]any)) map[string]any {
	b := pendingEnrichmentBody("t-term", user, func(b map[string]any) {
		b["target_state"] = target
		if target == "DONE" {
			b["result"] = doneRecovery(nil)
		} else {
			b["result"] = map[string]any{"chains": errorChains()}
			b["error"] = " abandoned "
		}
	})
	if mutate != nil {
		mutate(b)
	}
	return b
}

func setResult(extra map[string]any) func(map[string]any) {
	return func(b map[string]any) {
		r := b["result"].(map[string]any)
		for k, v := range extra {
			r[k] = v
		}
	}
}

// CA4.3, CA4.7, CA4.8, CA4.9, design §5.8: DONE and ERROR are served with the complete rules; each violation is rejected, no write.
func TestApplyEnrichmentTransition_DoneAndErrorRules(t *testing.T) {
	db := setupScanAPITestDB(t)
	ts := startEnrichmentAPI(t, db)
	defer ts.Close()
	user := uuid.New()
	scanID := seedSuccessScan(t, db, user, scan.StateSUCCESS)
	post := func(b map[string]any) map[string]any {
		_, got := postEnrichment(t, enrichmentURL(ts.URL, scanID.String(), uuid.NewString()), user, b)
		return got
	}
	type named struct {
		name string
		body map[string]any
	}
	// Accepted by the handler and applied on a missing row.
	valid := []named{
		{"DONE recovered", terminalBody("DONE", user, nil)},
		{"DONE unresolved", terminalBody("DONE", user, func(b map[string]any) {
			b["result"] = doneRecovery(map[string]any{"public_key_recovery": "unresolved", "public_key": nil, "transaction_hash": nil, "exposed_network": nil})
		})},
		{"DONE both sources", terminalBody("DONE", user, func(b map[string]any) { b["source_states"] = []string{"PENDING", "RUNNING"} })},
		{"ERROR", terminalBody("ERROR", user, nil)},
	}
	// Accepted by the handler, rejected by Apply on a missing row (design §5.8, Missing-row rules).
	missingRowRejected := []named{
		{"DONE all error", terminalBody("DONE", user, func(b map[string]any) { b["result"] = doneRecovery(map[string]any{"chains": errorChains()}) })},
		{"DONE from RUNNING", terminalBody("DONE", user, func(b map[string]any) { b["source_states"] = []string{"RUNNING"} })},
		{"ERROR from RUNNING", terminalBody("ERROR", user, func(b map[string]any) { b["source_states"] = []string{"RUNNING"} })},
		{"ERROR no result", terminalBody("ERROR", user, func(b map[string]any) { delete(b, "result") })},
	}
	for _, c := range valid {
		if got := post(c.body); got["outcome"] != "applied" {
			t.Fatalf("%s: %#v, want applied", c.name, got)
		}
		// remove the created row so the (scan, family) key is free for the next case
		if err := db.Unscoped().Where("scan_id = ?", scanID).Delete(&domain.ScanEnrichmentEntity{}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range missingRowRejected {
		if got := post(c.body); got["outcome"] != "rejected" || got["status"] != nil || len(enrichmentRows(t, db, scanID)) != 0 {
			t.Fatalf("%s: %#v, want rejected without status and no row", c.name, got)
		}
	}

	type bad struct {
		target string
		mut    func(map[string]any)
	}
	notObs := []map[string]any{{"chain_id": 1, "outcome": "not_observed"}}
	cases := map[string]bad{
		"DONE empty sources":      {"DONE", func(b map[string]any) { b["source_states"] = []string{} }},
		"DONE duplicate sources":  {"DONE", func(b map[string]any) { b["source_states"] = []string{"PENDING", "PENDING"} }},
		"DONE from DONE":          {"DONE", func(b map[string]any) { b["source_states"] = []string{"DONE"} }},
		"ERROR from ERROR":        {"ERROR", func(b map[string]any) { b["source_states"] = []string{"PENDING", "ERROR"} }},
		"PENDING from RUNNING":    {"PENDING", func(b map[string]any) { b["source_states"] = []string{"RUNNING"} }},
		"RUNNING two sources":     {"RUNNING", func(b map[string]any) { delete(b, "result"); b["source_states"] = []string{"PENDING", "RUNNING"} }},
		"ERROR blank error":       {"ERROR", func(b map[string]any) { b["error"] = "   " }},
		"ERROR no error":          {"ERROR", func(b map[string]any) { delete(b, "error") }},
		"DONE with error":         {"DONE", func(b map[string]any) { b["error"] = "x" }},
		"RUNNING with error":      {"RUNNING", func(b map[string]any) { delete(b, "result"); b["error"] = "x" }},
		"RUNNING with result":     {"RUNNING", func(b map[string]any) {}},
		"DONE no result":          {"DONE", func(b map[string]any) { delete(b, "result") }},
		"DONE empty chains":       {"DONE", setResult(map[string]any{"chains": []map[string]any{}})},
		"DONE chain_id zero":      {"DONE", setResult(map[string]any{"chains": []map[string]any{{"chain_id": 0, "outcome": "not_observed"}}})},
		"DONE duplicate chain":    {"DONE", setResult(map[string]any{"chains": []map[string]any{{"chain_id": 1, "outcome": "not_observed"}, {"chain_id": 1, "outcome": "not_observed"}}})},
		"DONE pending chain":      {"DONE", setResult(map[string]any{"chains": []map[string]any{{"chain_id": 1, "outcome": "pending"}}})},
		"DONE error without code": {"DONE", setResult(map[string]any{"chains": []map[string]any{{"chain_id": 1, "outcome": "error"}}})},
		"DONE code on observed":   {"DONE", setResult(map[string]any{"chains": []map[string]any{{"chain_id": 1, "outcome": "observed", "transaction_hash": "0x01", "code": "x"}}})},
		"DONE observed no hash":   {"DONE", setResult(map[string]any{"chains": []map[string]any{{"chain_id": 1, "outcome": "observed"}}})},
		"DONE hash on not_obs":    {"DONE", setResult(map[string]any{"chains": []map[string]any{{"chain_id": 1, "outcome": "not_observed", "transaction_hash": "0x01"}}})},
		"DONE deployer":           {"DONE", setResult(map[string]any{"chains": []map[string]any{{"chain_id": 1, "outcome": "not_observed", "deployer": "0xd"}}})},
		"DONE creation_tx_hash":   {"DONE", setResult(map[string]any{"chains": []map[string]any{{"chain_id": 1, "outcome": "not_observed", "creation_tx_hash": "0xc"}}})},
		"ERROR not_observed":      {"ERROR", setResult(map[string]any{"chains": notObs})},
		"ERROR empty chains":      {"ERROR", setResult(map[string]any{"chains": []map[string]any{}})},
		"DONE not_required":       {"DONE", setResult(map[string]any{"public_key_recovery": "not_required"})},
		"DONE no recovery":        {"DONE", setResult(map[string]any{"public_key_recovery": ""})},
		"recovered no key":        {"DONE", setResult(map[string]any{"public_key": ""})},
		"recovered no hash":       {"DONE", setResult(map[string]any{"transaction_hash": ""})},
		"recovered no network":    {"DONE", setResult(map[string]any{"exposed_network": ""})},
		"unresolved with key":     {"DONE", setResult(map[string]any{"public_key_recovery": "unresolved", "transaction_hash": "", "exposed_network": ""})},
		"unresolved with network": {"DONE", setResult(map[string]any{"public_key_recovery": "unresolved", "public_key": "", "transaction_hash": "", "exposed_network": "ethereum"})},
		"DONE related":            {"DONE", setResult(map[string]any{"related_addresses": []map[string]any{{"address": "0x01"}}})},
		"ERROR recovery":          {"ERROR", setResult(map[string]any{"public_key_recovery": "unresolved"})},
		"ERROR public_key":        {"ERROR", setResult(map[string]any{"public_key": "04"})},
		"ERROR transaction_hash":  {"ERROR", setResult(map[string]any{"transaction_hash": "0x01"})},
		"ERROR exposed_network":   {"ERROR", setResult(map[string]any{"exposed_network": "ethereum"})},
		"ERROR related":           {"ERROR", setResult(map[string]any{"related_addresses": []map[string]any{{"address": "0x01"}}})},
		"PENDING public_key":      {"PENDING", setResult(map[string]any{"public_key": "04"})},
		"PENDING related":         {"PENDING", setResult(map[string]any{"related_addresses": []map[string]any{{"address": "0x01"}}})},
	}
	for name, c := range cases {
		b := terminalBody("DONE", user, nil)
		switch c.target {
		case "ERROR":
			b = terminalBody("ERROR", user, nil)
		case "PENDING":
			b = pendingEnrichmentBody("t-term", user, nil)
		case "RUNNING":
			b = pendingEnrichmentBody("t-term", user, func(b map[string]any) { b["target_state"] = "RUNNING" })
		}
		c.mut(b)
		if got := post(b); got["outcome"] != "rejected" || got["status"] != nil {
			t.Fatalf("%s: %#v, want rejected without status", name, got)
		}
		if n := len(enrichmentRows(t, db, scanID)); n != 0 {
			t.Fatalf("%s: wrote a row", name)
		}
	}
}

// Design §5.8, error field: Command.Error comes only from ERROR bodies and is trimmed. PENDING and RUNNING targets
// reject a non-nil error (checked above); the Command reaching Apply is asserted here.
func TestEnrichmentCommand_ErrorFieldReachesCommandTrimmed(t *testing.T) {
	user := uuid.New()
	decode := func(b map[string]any) *enrichmentTransitionBody {
		raw, _ := json.Marshal(b)
		var body enrichmentTransitionBody
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		return &body
	}
	cmd, ok := enrichmentCommand(user, decode(terminalBody("ERROR", user, nil)))
	if !ok || cmd.Error != "abandoned" || cmd.TargetState != "ERROR" || len(cmd.Result.Chains) != 1 {
		t.Fatalf("ERROR: ok %v cmd %+v", ok, cmd)
	}
	cmd, ok = enrichmentCommand(user, decode(terminalBody("ERROR", user, func(b map[string]any) { delete(b, "result") })))
	if !ok || cmd.Result != nil || cmd.Error != "abandoned" {
		t.Fatalf("ERROR without result: ok %v cmd %+v", ok, cmd)
	}
	for _, body := range []map[string]any{terminalBody("DONE", user, nil), pendingEnrichmentBody("t", user, nil)} {
		cmd, ok = enrichmentCommand(user, decode(body))
		if !ok || cmd.Error != "" {
			t.Fatalf("%v: ok %v error %q", body["target_state"], ok, cmd.Error)
		}
	}
	for _, target := range []string{"DONE", "ERROR"} {
		cmd, ok = enrichmentCommand(user, decode(terminalBody(target, user, func(b map[string]any) { b["source_states"] = []string{"RUNNING"} })))
		if !ok || len(cmd.SourceStates) != 1 || cmd.SourceStates[0] != "RUNNING" {
			t.Fatalf("%s from RUNNING: ok %v sources %v", target, ok, cmd.SourceStates)
		}
	}
	for _, target := range []string{"PENDING", "RUNNING", "DONE"} {
		b := terminalBody("DONE", user, func(b map[string]any) { b["target_state"] = target; b["error"] = "x" })
		if _, ok := enrichmentCommand(user, decode(b)); ok {
			t.Fatalf("%s accepted a non-nil error", target)
		}
	}
}

// CA4.2, CA4.3, CA5.6, ET6, design §5.9: a DONE on an existing PENDING row merges the chains, writes the four history
// columns, and replays as already_applied; a DONE with an unmatched chain is rejected and writes nothing.
func TestApplyEnrichmentTransition_DoneOnExistingRow(t *testing.T) {
	db := setupScanAPITestDB(t)
	ts := startEnrichmentAPI(t, db)
	defer ts.Close()
	user := uuid.New()
	scanID := seedSuccessScan(t, db, user, scan.StateSUCCESS)
	url := enrichmentURL(ts.URL, scanID.String(), uuid.NewString())

	code, got := postEnrichment(t, url, user, pendingEnrichmentBody("t-pending", user, nil))
	assertEnrichmentOutcome(t, "create", code, got, "applied", "PENDING")

	unmatched := terminalBody("DONE", user, setResult(map[string]any{
		"chains": []map[string]any{{"chain_id": 1, "outcome": "observed", "transaction_hash": "0x01"}, {"chain_id": 5, "outcome": "not_observed"}},
	}))
	code, got = postEnrichment(t, url, user, unmatched)
	if got["outcome"] != "rejected" {
		t.Fatalf("unmatched chain: %#v", got)
	}
	if s := readSuccessScan(t, db, scanID); s.PublicKey != "" || s.PublicKeyRecovery != "" {
		t.Fatalf("rejected DONE wrote history columns: %+v", s)
	}

	done := terminalBody("DONE", user, setResult(map[string]any{
		"chains": []map[string]any{{"chain_id": 1, "outcome": "observed", "transaction_hash": "0x01"}},
	}))
	code, got = postEnrichment(t, url, user, done)
	assertEnrichmentOutcome(t, "done", code, got, "applied", "DONE")
	s := readSuccessScan(t, db, scanID)
	if s.PublicKey != "04ab" || s.TransactionHash != "0x01" || s.ExposedNetwork != "ethereum" || string(s.PublicKeyRecovery) != "recovered" {
		t.Fatalf("history columns %+v", s)
	}
	rows := enrichmentRows(t, db, scanID)
	if len(rows) != 1 || rows[0].Status != "DONE" || rows[0].TransitionID != "t-term" || rows[0].Error != "" {
		t.Fatalf("rows %+v", rows)
	}
	chains, err := rows[0].DecodeChains()
	if err != nil || len(chains) != 2 || chains[0].ChainID != 1 || chains[0].Outcome != "observed" || chains[1].ChainID != 10 {
		t.Fatalf("chains %+v err %v", chains, err)
	}

	code, got = postEnrichment(t, url, user, done)
	assertEnrichmentOutcome(t, "replay", code, got, "already_applied", "DONE")
}

func readSuccessScan(t *testing.T, db *gorm.DB, id uuid.UUID) domain.ScanResultEntity {
	t.Helper()
	var s domain.ScanResultEntity
	if err := db.Where("id = ?", id).First(&s).Error; err != nil {
		t.Fatal(err)
	}
	return s
}

const deployerAddr = "0xAbCdEf0123456789aBcDeF0123456789AbCdEf01"

// seedDeployerEnrichment seeds a PENDING deployer enrichment (chains 1 and 10 pending) with its enrichment ledger row.
func seedDeployerEnrichment(t *testing.T, db *gorm.DB, scanID, user uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	row := domain.ScanEnrichmentEntity{
		EnrichmentID: id, ScanID: scanID, Family: domain.EnrichmentFamilyDeployer, UserID: user,
		Status: domain.EnrichmentStatusPending, TransitionID: "t-seed",
		Chains: `[{"chain_id":1,"outcome":"pending"},{"chain_id":10,"outcome":"pending"}]`,
	}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	seedEnrichmentCredit(t, db, user, id)
	return id
}

func seedEnrichmentCredit(t *testing.T, db *gorm.DB, user, id uuid.UUID) {
	t.Helper()
	if err := db.Create(&domain.ScanUsageEventEntity{UserID: user, ScanID: id, ScanKind: "enrichment"}).Error; err != nil {
		t.Fatal(err)
	}
}

func creditRows(t *testing.T, db *gorm.DB, id uuid.UUID) int64 {
	t.Helper()
	var n int64
	if err := db.Model(&domain.ScanUsageEventEntity{}).Where("scan_id = ?", id).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

// deployerDoneBody is a valid deployer DONE body over chains 1 (observed) and 10 (not_observed); mutate edits it.
func deployerDoneBody(user uuid.UUID, mutate func(map[string]any)) map[string]any {
	b := pendingEnrichmentBody("t-dep", user, func(b map[string]any) {
		b["family"], b["target_state"], b["quota_action"] = "deployer", "DONE", "keep"
		b["result"] = map[string]any{
			"chains": []map[string]any{
				{"chain_id": 1, "outcome": "observed", "deployer": deployerAddr, "creation_tx_hash": "0xabc1"},
				{"chain_id": 10, "outcome": "not_observed"},
			},
			"related_addresses": []map[string]any{{"role": "deployer", "chain_id": 1, "address": deployerAddr}},
		}
	})
	if mutate != nil {
		mutate(b)
	}
	return b
}

func resultOf(b map[string]any) map[string]any { return b["result"].(map[string]any) }

func chainOf(b map[string]any, i int) map[string]any {
	return resultOf(b)["chains"].([]map[string]any)[i]
}

// CA3.1, design §5.22 rules 1 to 3 and §5.21 rule 3: a valid deployer DONE is applied, and each violation is rejected
// with no write (the enrichment stays PENDING and its credit stays).
func TestApplyEnrichmentTransition_DeployerRules(t *testing.T) {
	db := setupScanAPITestDB(t)
	ts := startEnrichmentAPI(t, db)
	defer ts.Close()
	user := uuid.New()
	scanID := seedSuccessScan(t, db, user, scan.StateSUCCESS)

	okID := seedDeployerEnrichment(t, db, scanID, user)
	code, got := postEnrichment(t, enrichmentURL(ts.URL, scanID.String(), okID.String()), user, deployerDoneBody(user, nil))
	assertEnrichmentOutcome(t, "valid deployer DONE", code, got, "applied", "DONE")

	setRecovery := func(k, v string) func(map[string]any) {
		return func(b map[string]any) { resultOf(b)[k] = v }
	}
	cases := map[string]func(map[string]any){
		"observed without deployer": func(b map[string]any) { delete(chainOf(b, 0), "deployer") },
		"deployer 0x12":             func(b map[string]any) { chainOf(b, 0)["deployer"] = "0x12" },
		"deployer on not_observed":  func(b map[string]any) { chainOf(b, 1)["deployer"] = deployerAddr },
		"deployer on error": func(b map[string]any) {
			chainOf(b, 1)["outcome"], chainOf(b, 1)["code"], chainOf(b, 1)["deployer"] = "error", "rpc", deployerAddr
		},
		"whitespace-only creation_tx_hash":   func(b map[string]any) { chainOf(b, 0)["creation_tx_hash"] = "   " },
		"creation_tx_hash on not_observed":   func(b map[string]any) { chainOf(b, 1)["creation_tx_hash"] = "0xabc2" },
		"transaction_hash on deployer chain": func(b map[string]any) { chainOf(b, 0)["transaction_hash"] = "0x01" },
		"public_key":                         setRecovery("public_key", "04ab"),
		"transaction_hash":                   setRecovery("transaction_hash", "0x01"),
		"exposed_network":                    setRecovery("exposed_network", "ethereum"),
		"public_key_recovery":                setRecovery("public_key_recovery", "unresolved"),
		"related entry missing":              func(b map[string]any) { delete(resultOf(b), "related_addresses") },
		"related entry for non-observed": func(b map[string]any) {
			resultOf(b)["related_addresses"] = append(resultOf(b)["related_addresses"].([]map[string]any), map[string]any{"role": "deployer", "chain_id": 10, "address": deployerAddr})
		},
		"related entry with another role": func(b map[string]any) {
			resultOf(b)["related_addresses"].([]map[string]any)[0]["role"] = "delegation_target"
		},
		"related entry with another address": func(b map[string]any) {
			resultOf(b)["related_addresses"].([]map[string]any)[0]["address"] = "0x1111111111111111111111111111111111111111"
		},
		"DONE with quota none":    func(b map[string]any) { b["quota_action"] = "none" },
		"DONE with quota release": func(b map[string]any) { b["quota_action"] = "release" },
		"ERROR with quota keep": func(b map[string]any) {
			b["target_state"], b["error"], b["quota_action"] = "ERROR", "abandoned", "keep"
			b["result"] = map[string]any{"chains": errorChains()}
		},
	}
	for name, mutate := range cases {
		scanID := seedSuccessScan(t, db, user, scan.StateSUCCESS)
		id := seedDeployerEnrichment(t, db, scanID, user)
		code, got := postEnrichment(t, enrichmentURL(ts.URL, scanID.String(), id.String()), user, deployerDoneBody(user, mutate))
		assertEnrichmentOutcome(t, name, code, got, "rejected", "")
		var row domain.ScanEnrichmentEntity
		if err := db.Where("enrichment_id = ?", id).First(&row).Error; err != nil {
			t.Fatal(err)
		}
		if row.Status != domain.EnrichmentStatusPending || row.TransitionID != "t-seed" || creditRows(t, db, id) != 1 {
			t.Fatalf("%s: wrote on a rejection: %+v", name, row)
		}
	}

	// ERROR with release is the valid pairing.
	scanID = seedSuccessScan(t, db, user, scan.StateSUCCESS)
	errID := seedDeployerEnrichment(t, db, scanID, user)
	errBody := terminalBody("ERROR", user, func(b map[string]any) { b["family"], b["quota_action"] = "deployer", "release" })
	code, got = postEnrichment(t, enrichmentURL(ts.URL, scanID.String(), errID.String()), user, errBody)
	assertEnrichmentOutcome(t, "valid deployer ERROR", code, got, "applied", "ERROR")
	if n := creditRows(t, db, errID); n != 0 {
		t.Fatalf("ERROR with release left %d credit rows", n)
	}
}

// CA3.1, design §5.22 rule 3 and §5.21 rule 3: PENDING takes no related_addresses, and only quota none.
func TestApplyEnrichmentTransition_DeployerPendingRules(t *testing.T) {
	db := setupScanAPITestDB(t)
	ts := startEnrichmentAPI(t, db)
	defer ts.Close()
	user := uuid.New()
	scanID := seedSuccessScan(t, db, user, scan.StateSUCCESS)
	cases := map[string]func(map[string]any){
		"related_addresses on PENDING": func(b map[string]any) {
			resultOf(b)["related_addresses"] = []map[string]any{{"role": "deployer", "chain_id": 1, "address": deployerAddr}}
		},
		"PENDING with keep":    func(b map[string]any) { b["quota_action"] = "keep" },
		"PENDING with release": func(b map[string]any) { b["quota_action"] = "release" },
	}
	for name, mutate := range cases {
		body := deployerPendingBody(user, mutate)
		code, got := postEnrichment(t, enrichmentURL(ts.URL, scanID.String(), uuid.NewString()), user, body)
		assertEnrichmentOutcome(t, name, code, got, "rejected", "")
	}
	if n := len(enrichmentRows(t, db, scanID)); n != 0 {
		t.Fatalf("rejections wrote %d rows", n)
	}
}

func deployerPendingBody(user uuid.UUID, mutate func(map[string]any)) map[string]any {
	return pendingEnrichmentBody("t-dep-p", user, func(b map[string]any) {
		b["family"] = "deployer"
		b["result"] = map[string]any{"chains": []map[string]any{{"chain_id": 1, "outcome": "pending"}, {"chain_id": 10, "outcome": "pending"}}}
		if mutate != nil {
			mutate(b)
		}
	})
}

// CA3.2, design §5.22 rule 5: a missing deployer row is created PENDING only; DONE and ERROR on it are rejected with
// no row and no credit move.
func TestApplyEnrichmentTransition_DeployerCreatesPendingOnly(t *testing.T) {
	db := setupScanAPITestDB(t)
	ts := startEnrichmentAPI(t, db)
	defer ts.Close()
	user := uuid.New()
	scanID := seedSuccessScan(t, db, user, scan.StateSUCCESS)

	id := uuid.New()
	code, got := postEnrichment(t, enrichmentURL(ts.URL, scanID.String(), id.String()), user, deployerPendingBody(user, nil))
	assertEnrichmentOutcome(t, "deployer PENDING", code, got, "applied", "PENDING")
	rows := enrichmentRows(t, db, scanID)
	if len(rows) != 1 || rows[0].EnrichmentID != id || rows[0].Family != "deployer" || rows[0].Status != "PENDING" {
		t.Fatalf("rows %+v", rows)
	}

	doneID, errID := uuid.New(), uuid.New()
	seedEnrichmentCredit(t, db, user, doneID)
	seedEnrichmentCredit(t, db, user, errID)
	code, got = postEnrichment(t, enrichmentURL(ts.URL, scanID.String(), doneID.String()), user, deployerDoneBody(user, nil))
	assertEnrichmentOutcome(t, "DONE on missing row", code, got, "rejected", "")
	errBody := terminalBody("ERROR", user, func(b map[string]any) { b["family"], b["quota_action"] = "deployer", "release" })
	code, got = postEnrichment(t, enrichmentURL(ts.URL, scanID.String(), errID.String()), user, errBody)
	assertEnrichmentOutcome(t, "ERROR on missing row", code, got, "rejected", "")
	if n := len(enrichmentRows(t, db, scanID)); n != 1 {
		t.Fatalf("rejections created rows: %d rows", n)
	}
	if creditRows(t, db, doneID) != 1 || creditRows(t, db, errID) != 1 {
		t.Fatal("a rejection moved credit")
	}
}

// CA3.3, design §5.22 rule 4: an accepted DONE stores deployer and creation_tx_hash trimmed and lowercased, keeps the
// credit, and inserts its related row (§5.23 rule 1).
func TestApplyEnrichmentTransition_DeployerDoneStoresChains(t *testing.T) {
	db := setupScanAPITestDB(t)
	ts := startEnrichmentAPI(t, db)
	defer ts.Close()
	user := uuid.New()
	scanID := seedSuccessScan(t, db, user, scan.StateSUCCESS)
	id := seedDeployerEnrichment(t, db, scanID, user)

	body := deployerDoneBody(user, func(b map[string]any) {
		chainOf(b, 0)["deployer"] = "  " + deployerAddr + " "
		chainOf(b, 0)["creation_tx_hash"] = " 0xABC1DEf "
	})
	code, got := postEnrichment(t, enrichmentURL(ts.URL, scanID.String(), id.String()), user, body)
	assertEnrichmentOutcome(t, "deployer DONE", code, got, "applied", "DONE")

	var row domain.ScanEnrichmentEntity
	if err := db.Where("enrichment_id = ?", id).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	chains, err := row.DecodeChains()
	if err != nil || len(chains) != 2 {
		t.Fatalf("chains %+v err %v", chains, err)
	}
	if chains[0].ChainID != 1 || chains[0].Outcome != "observed" || chains[0].Deployer != strings.ToLower(deployerAddr) || chains[0].CreationTxHash != "0xabc1def" {
		t.Fatalf("chain 1 %+v", chains[0])
	}
	if chains[1].Deployer != "" || chains[1].CreationTxHash != "" {
		t.Fatalf("chain 10 %+v", chains[1])
	}
	if creditRows(t, db, id) != 1 {
		t.Fatal("keep must leave the credit row")
	}
	// Design §5.23 rule 1: one deployer row per related_addresses entry of the body (one here), tied to the enrichment.
	wantRelated := len(resultOf(body)["related_addresses"].([]map[string]any))
	var related []domain.ScanRelatedAddressEntity
	if err := db.Where("scan_id = ?", scanID).Find(&related).Error; err != nil || len(related) != wantRelated {
		t.Fatalf("related rows %d err %v, want %d", len(related), err, wantRelated)
	}
	if related[0].Role != "deployer" || related[0].EnrichmentID == nil || *related[0].EnrichmentID != id {
		t.Fatalf("related row %+v, want role deployer and enrichment_id %s", related[0], id)
	}
}

// Plan open item (OC-P62a review), design §5.21 rule 3: the pairing of family and target with quota_action.
func TestQuotaForEnrichment_Pairing(t *testing.T) {
	cases := []struct {
		family, target, want string
		ok                   bool
	}{
		{"history", "PENDING", "none", true},
		{"history", "DONE", "none", true},
		{"history", "ERROR", "none", true},
		{"deployer", "PENDING", "none", true},
		{"deployer", "RUNNING", "none", true},
		{"deployer", "DONE", "keep", true},
		{"deployer", "ERROR", "release", true},
		{"deployer", "SUCCESS", "", false},
		{"x", "DONE", "", false},
	}
	for _, c := range cases {
		got, ok := quotaForEnrichment(c.family, c.target)
		if got != c.want || ok != c.ok {
			t.Errorf("quotaForEnrichment(%q, %q) = (%q, %v), want (%q, %v)", c.family, c.target, got, ok, c.want, c.ok)
		}
	}
}
