package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSuggestRequestCardsRanksByBlockRisk(t *testing.T) {
	a := testApp(t)
	avoidMonthEnd(t)
	chief, merchant, _, fixtureCard := fixtures(t, a)
	exec := func(q string, args ...interface{}) {
		t.Helper()
		if _, err := a.db.Exec(q, args...); err != nil {
			t.Fatal(q, err)
		}
	}
	risky, safe, safe2 := id(), id(), id()
	exec("INSERT INTO banks(id,code,name) VALUES($1,'RISK','Рискованный банк'),($2,'SAFE','Спокойный банк'),($3,'SAFE2','Второй банк')", risky, safe, safe2)
	n := 0
	card := func(bank, status string) string {
		t.Helper()
		n++
		cardID := id()
		last4 := strings.Repeat("0", 4-len(itoa(n))) + itoa(n)
		exec("INSERT INTO cards(id,bank_id,owner_label,mask,last4,status) VALUES($1,$2,'Синтетика',$3,$4,$5)", cardID, bank, "111111******"+last4, last4, status)
		if err := savePAN(cardID, "111111000000"+last4); err != nil {
			t.Fatal(err)
		}
		exec("INSERT INTO audit_events(id,at,channel,action,object_type,object_id,outcome) VALUES($1,now()-interval '1 day','web','catalog_create','card',$2,'success')", id(), cardID)
		return cardID
	}
	exec("INSERT INTO audit_events(id,at,channel,action,object_type,object_id,outcome) VALUES($1,now()-interval '1 day','web','catalog_create','card',$2,'success')", id(), fixtureCard)
	payments := map[string][]struct {
		cents int64
		date  time.Time
	}{}
	pay := func(cardID string, cents int64, at time.Time) {
		payments[cardID] = append(payments[cardID], struct {
			cents int64
			date  time.Time
		}{cents, at})
	}
	now := time.Now()
	old := now.AddDate(0, 0, -40)
	for i := 0; i < 3; i++ {
		blocked := card(risky, "blocked")
		pay(blocked, 25000000, old)
	}
	riskyActive := card(risky, "active")
	pay(riskyActive, 24500000, old)
	plain := card(safe, "active")
	overloaded := card(safe, "active")
	pay(overloaded, 25000000, now.AddDate(0, 0, -1))
	pay(overloaded, 24900000, now.AddDate(0, 0, -3))
	heavy := card(safe, "active")
	pay(heavy, 300000000, old)
	pay(heavy, 24000000, now.AddDate(0, 0, -2))
	pending := card(safe2, "active")
	plastic := card(safe2, "active")
	virtual := card(safe2, "active")
	exec("UPDATE cards SET physical_card_id=$1 WHERE id=$2", plastic, virtual)
	for i := 0; i < 20; i++ {
		pay(card(safe2, "active"), 24000000, old) // history keeps safe2 block rate low
	}
	for cardID, list := range payments {
		for _, p := range list {
			source, rid := id(), id()
			exec("INSERT INTO source_documents(id,kind,filename,sha256,media_type,byte_size,storage_path,uploader_id) VALUES($1::uuid,'manual','synthetic',$1::text,'application/json',0,'synthetic',$2)", source, chief.ID)
			exec("INSERT INTO registries(id,merchant_id,source_id,external_ref,status,total_cents,payment_date) VALUES($1,$2,$3,$4,'posted',$5,$6)", rid, merchant, source, "SUG-"+rid, p.cents, p.date.Format("2006-01-02"))
			exec("INSERT INTO registry_rows(id,registry_id,row_no,raw,card_id,amount_cents) VALUES($1,$2,1,'{}',$3,$4)", id(), rid, cardID, p.cents)
		}
	}
	contact := id()
	exec("INSERT INTO payment_contacts(id,full_name,phone,created_by) VALUES($1,'Синтетический Контакт','+79990000001',$2)", contact, chief.ID)
	if code, out := req(t, a.createPaymentRequest, chief, M{"external_ref": "SUG-OPEN", "mode": "cards", "merchant_id": merchant, "rows": []M{{"card_id": pending, "contact_id": contact}}}); code != 201 {
		t.Fatal(code, out)
	}

	call := func(u User, query string) (int, M) {
		w := httptest.NewRecorder()
		a.suggestRequestCards(w, httptest.NewRequest(http.MethodGet, "/api/payment-request/suggest-cards?"+query, nil), u)
		var out M
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	for _, role := range []string{"collector", "accountant", "auditor"} {
		if code, _ := call(User{ID: chief.ID, Role: role}, "count=3"); code != 403 {
			t.Fatal("role got suggestions", role, code)
		}
	}
	for _, q := range []string{"", "count=0", "count=501", "count=x"} {
		if code, _ := call(chief, q); code != 400 {
			t.Fatal("invalid count accepted", q, code)
		}
	}
	code, out := call(User{ID: chief.ID, Role: "operator"}, "count=50")
	if code != 200 {
		t.Fatal(code, out)
	}
	items := out["items"].([]interface{})
	byID, order := map[string]M{}, []string{}
	for _, raw := range items {
		item := M(raw.(map[string]interface{}))
		if _, leaked := item["turnover"]; leaked {
			t.Fatal("operator sees turnover", item)
		}
		byID[item["id"].(string)] = item
		order = append(order, item["id"].(string))
	}
	if _, ok := byID[overloaded]; ok {
		t.Fatal("card over weekly cap suggested")
	}
	if out["skipped_recent"].(float64) != 1 {
		t.Fatal("skipped count", out["skipped_recent"])
	}
	_, hasPlastic := byID[plastic]
	_, hasVirtual := byID[virtual]
	if hasPlastic == hasVirtual {
		t.Fatal("balance group must appear exactly once", hasPlastic, hasVirtual)
	}
	if byID[pending]["recent_payments"].(float64) != 1 || byID[pending]["risk"] != "medium" {
		t.Fatal("open request not counted", byID[pending])
	}
	if byID[riskyActive]["risk"] != "high" || !strings.Contains(strings.Join(toStrings(byID[riskyActive]["reasons"]), ","), "банк") {
		t.Fatal("risky bank not flagged", byID[riskyActive])
	}
	if byID[heavy]["risk"] != "high" {
		t.Fatal("heavy card not flagged", byID[heavy])
	}
	pos := func(cardID string) int {
		for i, v := range order {
			if v == cardID {
				return i
			}
		}
		t.Fatal("card missing", cardID)
		return -1
	}
	for _, safer := range []string{plain, fixtureCard} {
		if pos(safer) > pos(riskyActive) || pos(safer) > pos(heavy) || pos(safer) > pos(pending) {
			t.Fatal("low-risk card ranked after risky ones", order)
		}
	}
	if byID[plain]["risk"] != "low" {
		t.Fatal("plain card risk", byID[plain])
	}
	// The safest bank wins the first picks, but the same-bank penalty brings
	// in another bank before a fourth card from it.
	_, three := call(chief, "count=3")
	banks := map[interface{}]bool{}
	for _, item := range three["items"].([]interface{}) {
		banks[item.(map[string]interface{})["bank"]] = true
	}
	if len(three["items"].([]interface{})) != 3 || len(banks) < 2 {
		t.Fatal("banks are not spread", three)
	}
	// Card usage: sums, payment count, counterparties and this merchant's payments.
	other := id()
	exec("INSERT INTO merchants(id,code,name) VALUES($1,'OTHER','Другой мерчант')", other)
	source, rid := id(), id()
	exec("INSERT INTO source_documents(id,kind,filename,sha256,media_type,byte_size,storage_path,uploader_id) VALUES($1::uuid,'manual','synthetic',$1::text,'application/json',0,'synthetic',$2)", source, chief.ID)
	exec("INSERT INTO registries(id,merchant_id,source_id,external_ref,status,total_cents,payment_date) VALUES($1,$2,$3,'SUG-OTHER','posted',12345,$4)", rid, other, source, now.Format("2006-01-02"))
	exec("INSERT INTO registry_rows(id,registry_id,row_no,raw,card_id,amount_cents) VALUES($1,$2,1,'{}',$3,12345)", id(), rid, heavy)
	stats := func(u User, merchantID string) (int, M) {
		w := httptest.NewRecorder()
		a.requestCardStats(w, httptest.NewRequest(http.MethodGet, "/api/payment-request/card-stats?merchant_id="+merchantID, nil), u)
		var out M
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	if code, _ := stats(User{ID: chief.ID, Role: "accountant"}, merchant); code != 403 {
		t.Fatal("accountant got card stats", code)
	}
	if code, _ := stats(chief, "bad"); code != 400 {
		t.Fatal("invalid merchant accepted", code)
	}
	code, got := stats(User{ID: chief.ID, Role: "operator"}, other)
	if code != 200 {
		t.Fatal(code, got)
	}
	cardsStats := got["cards"].(map[string]interface{})
	h := cardsStats[heavy].(map[string]interface{})
	if h["turnover"] != "3240123.45" || h["payments"].(float64) != 3 || h["counterparties"].(float64) != 2 || h["merchant_payments"].(float64) != 1 || h["last_payment"] != now.Format("2006-01-02") {
		t.Fatal("heavy card stats", h)
	}
	if _, ok := cardsStats[plain]; ok {
		t.Fatal("card without payments has stats")
	}
	// Suggestions are read-only.
	var audits int
	if err := a.db.QueryRow("SELECT count(*) FROM audit_events WHERE action LIKE 'payment_request%'").Scan(&audits); err != nil || audits != 1 {
		t.Fatal("suggestion wrote audit/data", audits, err)
	}
}

func toStrings(v interface{}) []string {
	out := []string{}
	for _, x := range v.([]interface{}) {
		out = append(out, x.(string))
	}
	return out
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestSuggestSkipsStaleUsedLiveAndBankLimitedCards(t *testing.T) {
	a := testApp(t)
	avoidMonthEnd(t)
	chief, merchant, _, _ := fixtures(t, a)
	exec := func(q string, args ...interface{}) {
		t.Helper()
		if _, err := a.db.Exec(q, args...); err != nil {
			t.Fatal(q, err)
		}
	}
	exec("UPDATE cards SET status='retired'") // fixture card is out of the way
	bank, limited := id(), id()
	exec("INSERT INTO banks(id,code,name) VALUES($1,'FRESH','Банк свежих карт'),($2,'LIM','Банк с лимитом')", bank, limited)
	n := 0
	card := func(bankID string, ageDays int, live bool) string {
		t.Helper()
		n++
		cardID, last4 := id(), strings.Repeat("0", 4-len(itoa(n)))+itoa(n)
		exec("INSERT INTO cards(id,bank_id,owner_label,mask,last4,live) VALUES($1,$2,'Синтетика',$3,$4,$5)", cardID, bankID, "222222******"+last4, last4, live)
		if err := savePAN(cardID, "222222000000"+last4); err != nil {
			t.Fatal(err)
		}
		exec("INSERT INTO audit_events(id,at,channel,action,object_type,object_id,outcome) VALUES($1,now()-make_interval(days=>$3),'web','catalog_create','card',$2,'success')", id(), cardID, ageDays)
		return cardID
	}
	pay := func(cardID string, cents int64, daysAgo int) {
		t.Helper()
		source, rid := id(), id()
		exec("INSERT INTO source_documents(id,kind,filename,sha256,media_type,byte_size,storage_path,uploader_id) VALUES($1::uuid,'manual','synthetic',$1::text,'application/json',0,'synthetic',$2)", source, chief.ID)
		exec("INSERT INTO registries(id,merchant_id,source_id,external_ref,status,total_cents,payment_date) VALUES($1,$2,$3,$4,'posted',$5,current_date-$6::int)", rid, merchant, source, "FR-"+rid, cents, daysAgo)
		exec("INSERT INTO registry_rows(id,registry_id,row_no,raw,card_id,amount_cents) VALUES($1,$2,1,'{}',$3,$4)", id(), rid, cardID, cents)
	}
	post := func(cardID, event, side string, cents int64, reversalOf interface{}) string {
		t.Helper()
		entry := id()
		exec("INSERT INTO journal_entries(id,event_type,event_id,occurred_at,recognition_at,actor_id,idempotency_key,reversal_of) VALUES($1::uuid,$2,$1::uuid,now(),now(),$3,$5,$4)", entry, event, chief.ID, reversalOf, "test-"+entry)
		other := map[string]string{"debit": "credit", "credit": "debit"}[side]
		exec("INSERT INTO postings(id,entry_id,account,side,amount_cents,card_id) VALUES($1,$3,'1100',$4,$5,$6),($2,$3,'3100',$7,$5,NULL)", id(), id(), entry, side, cents, cardID, other)
		return entry
	}
	fresh := card(bank, 1, false)
	older := card(bank, 8, false)
	staleNew := card(bank, 20, false) // added 20 days ago, never used
	staleUsed := card(bank, 30, false)
	pay(staleUsed, 24000000, 15) // last use 15 days ago
	recentUse := card(bank, 30, false)
	pay(recentUse, 24000000, 3) // old card, used 3 days ago: still in circulation
	liveNew := card(bank, 2, true)
	liveUsed := card(bank, 2, true)
	pay(liveUsed, 24000000, 1)
	liveRequested := card(bank, 2, true)
	contact := id()
	exec("INSERT INTO payment_contacts(id,full_name,phone,created_by) VALUES($1,'Синтетический Контакт','+79990000002',$2)", contact, chief.ID)
	if code, out := req(t, a.createPaymentRequest, chief, M{"external_ref": "LIVE-OPEN", "mode": "cards", "merchant_id": merchant, "rows": []M{{"card_id": liveRequested, "contact_id": contact}}}); code != 201 {
		t.Fatal(code, out)
	}
	roomy := card(limited, 1, false)
	tight := card(limited, 1, false)
	// 300 000 ₽ limit: tight withdrew 100 000 this month and holds 0, so only 200 000 left.
	post(tight, "registry", "debit", 10000000, nil)
	w1 := post(tight, "withdrawal", "credit", 15000000, nil)
	post(tight, "reversal", "debit", 5000000, w1) // a reversed part frees the limit again

	limitCall := func(u User, body M) int {
		code, _ := req(t, a.bankWithdrawalLimit, u, body)
		return code
	}
	if limitCall(User{ID: chief.ID, Role: "accountant"}, M{"bank_id": limited, "limit": "300000"}) != 403 {
		t.Fatal("accountant set bank limit")
	}
	for _, bad := range []string{"0", "-5", "abc", "1,234"} {
		if limitCall(chief, M{"bank_id": limited, "limit": bad}) != 400 {
			t.Fatal("bad limit accepted", bad)
		}
	}
	if limitCall(User{ID: chief.ID, Role: "operator"}, M{"bank_id": limited, "limit": "300 000"}) != 200 {
		t.Fatal("operator could not set limit")
	}
	var limitCents int64
	if err := a.db.QueryRow("SELECT withdrawal_limit_cents FROM banks WHERE id=$1", limited).Scan(&limitCents); err != nil || limitCents != 30000000 {
		t.Fatal("limit not stored", limitCents, err)
	}

	w := httptest.NewRecorder()
	a.suggestRequestCards(w, httptest.NewRequest(http.MethodGet, "/api/payment-request/suggest-cards?count=50", nil), chief)
	var out M
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	ids := []string{}
	byID := map[string]M{}
	for _, raw := range out["items"].([]interface{}) {
		item := M(raw.(map[string]interface{}))
		ids = append(ids, item["id"].(string))
		byID[item["id"].(string)] = item
	}
	for _, skipped := range []string{staleNew, staleUsed, liveUsed, liveRequested, tight} {
		if _, ok := byID[skipped]; ok {
			t.Fatal("card should be skipped", skipped, ids)
		}
	}
	for _, kept := range []string{fresh, older, recentUse, liveNew, roomy} {
		if _, ok := byID[kept]; !ok {
			t.Fatal("card should be suggested", kept, ids)
		}
	}
	if out["skipped_stale"].(float64) != 2 || out["skipped_live"].(float64) != 2 || out["skipped_limit"].(float64) != 1 {
		t.Fatal("skip counters", out)
	}
	position := map[string]int{}
	for i, v := range ids {
		position[v] = i
	}
	if position[fresh] > position[older] {
		t.Fatal("fresher card ranked after older one", ids)
	}
	markers := byID[liveNew]["markers"].(map[string]interface{})
	if markers["live"] != true || markers["live_used"] != false {
		t.Fatal("live marker", markers)
	}
	roomyMarkers := byID[roomy]["markers"].(map[string]interface{})
	if roomyMarkers["limit_headroom"] != "300000.00" || roomyMarkers["limit_blocked"] != false {
		t.Fatal("roomy limit marker", roomyMarkers)
	}

	// Manual selection shows the same markers for every active card.
	w = httptest.NewRecorder()
	a.requestCardStats(w, httptest.NewRequest(http.MethodGet, "/api/payment-request/card-stats", nil), User{ID: chief.ID, Role: "operator"})
	var stats M
	_ = json.Unmarshal(w.Body.Bytes(), &stats)
	all := stats["markers"].(map[string]interface{})
	tm := all[tight].(map[string]interface{})
	if tm["limit_headroom"] != "200000.00" || tm["limit_blocked"] != true {
		t.Fatal("tight limit marker", tm)
	}
	if all[staleNew].(map[string]interface{})["stale"] != true || all[liveUsed].(map[string]interface{})["live_used"] != true {
		t.Fatal("stale/live markers", all[staleNew], all[liveUsed])
	}

	// Clearing the limit returns the card to the pool; every change is audited.
	if limitCall(chief, M{"bank_id": limited, "limit": ""}) != 200 {
		t.Fatal("limit not cleared")
	}
	var audits int
	if err := a.db.QueryRow("SELECT count(*) FROM audit_events WHERE action='bank_withdrawal_limit_change' AND object_id=$1", limited).Scan(&audits); err != nil || audits != 2 {
		t.Fatal("limit audit", audits, err)
	}

	// «Живая» is edited in the card form and audited once per real change.
	for i := 0; i < 2; i++ {
		if code, out := req(t, a.catalogUpdate, User{ID: chief.ID, Role: "operator"}, M{"kind": "card", "id": fresh, "owner_label": "Синтетика", "live": "true"}); code != 200 {
			t.Fatal(code, out)
		}
	}
	if code, _ := req(t, a.catalogUpdate, chief, M{"kind": "card", "id": fresh, "owner_label": "Синтетика", "live": "maybe"}); code != 400 {
		t.Fatal("invalid live accepted", code)
	}
	var live bool
	if err := a.db.QueryRow("SELECT live FROM cards WHERE id=$1", fresh).Scan(&live); err != nil || !live {
		t.Fatal("live not saved", err)
	}
	if err := a.db.QueryRow("SELECT count(*) FROM audit_events WHERE action='card_live_change' AND object_id=$1", fresh).Scan(&audits); err != nil || audits != 1 {
		t.Fatal("live audit", audits, err)
	}
}

// These scenarios use the database clock for their data; on the last day of a
// month the limit exception would change them, so they run as of yesterday.
func avoidMonthEnd(t *testing.T) {
	t.Helper()
	if lastMonthDay(time.Now()) {
		appNow = func() time.Time { return time.Now().Add(-24 * time.Hour) }
		t.Cleanup(func() { appNow = time.Now })
	}
}

func TestMonthEndIgnoresWithdrawalLimit(t *testing.T) {
	a := testApp(t)
	chief, merchant, _, _ := fixtures(t, a)
	t.Cleanup(func() { appNow = time.Now })
	exec := func(q string, args ...interface{}) {
		t.Helper()
		if _, err := a.db.Exec(q, args...); err != nil {
			t.Fatal(q, err)
		}
	}
	loc, _ := time.LoadLocation("Europe/Moscow")
	local := time.Now().In(loc)
	lastDay := time.Date(local.Year(), local.Month()+1, 0, 12, 0, 0, 0, loc)
	dayBefore := lastDay.Add(-24 * time.Hour)
	exec("UPDATE cards SET status='retired'")
	bank := id()
	exec("INSERT INTO banks(id,code,name,withdrawal_limit_cents) VALUES($1,'ME','Банк конца месяца',30000000)", bank)
	card := func(last4, status string) string {
		t.Helper()
		cardID := id()
		var until interface{}
		if status == "limit" {
			until = lastDay.AddDate(0, 0, 1)
		}
		exec("INSERT INTO cards(id,bank_id,owner_label,mask,last4,status,limit_until) VALUES($1,$2,'Синтетика',$3,$4,$5,$6)", cardID, bank, "333333******"+last4, last4, status, until)
		if err := savePAN(cardID, "333333000000"+last4); err != nil {
			t.Fatal(err)
		}
		exec("INSERT INTO audit_events(id,at,channel,action,object_type,object_id,outcome) VALUES($1,$3,'web','catalog_create','card',$2,'success')", id(), cardID, dayBefore.Add(-24*time.Hour))
		return cardID
	}
	nearLimit := card("0001", "active")
	inLimit := card("0002", "limit")
	// 150 000 ₽ withdrawn this month: 150 000 left, less than one typical payment.
	entry := id()
	exec("INSERT INTO journal_entries(id,event_type,event_id,occurred_at,recognition_at,actor_id,idempotency_key) VALUES($1::uuid,'withdrawal',$1::uuid,$2,$2,$3,$4)", entry, dayBefore, chief.ID, "me-"+entry)
	exec("INSERT INTO postings(id,entry_id,account,side,amount_cents,card_id) VALUES($1,$3,'1100','credit',15000000,$4),($2,$3,'3100','debit',15000000,NULL)", id(), id(), entry, nearLimit)
	contact := id()
	exec("INSERT INTO payment_contacts(id,full_name,phone,created_by) VALUES($1,'Синтетический Контакт','+79990000003',$2)", contact, chief.ID)

	suggest := func() map[string]M {
		t.Helper()
		w := httptest.NewRecorder()
		a.suggestRequestCards(w, httptest.NewRequest(http.MethodGet, "/api/payment-request/suggest-cards?count=10", nil), chief)
		var out M
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		byID := map[string]M{}
		for _, raw := range out["items"].([]interface{}) {
			item := M(raw.(map[string]interface{}))
			byID[item["id"].(string)] = item
		}
		return byID
	}
	request := func(ref string) int {
		code, _ := req(t, a.createPaymentRequest, chief, M{"external_ref": ref, "mode": "cards", "merchant_id": merchant, "rows": []M{{"card_id": inLimit, "contact_id": contact}}})
		return code
	}

	appNow = func() time.Time { return dayBefore }
	if got := suggest(); len(got) != 0 {
		t.Fatal("limited cards suggested before the last day", got)
	}
	if code := request("ME-BEFORE"); code != 400 {
		t.Fatal("card in «Лимит» accepted before the last day", code)
	}

	appNow = func() time.Time { return lastDay }
	got := suggest()
	if len(got) != 2 {
		t.Fatal("last day should allow both cards", got)
	}
	nm := got[nearLimit]["markers"].(map[string]interface{})
	if nm["month_end"] != true || nm["limit_blocked"] != false || nm["limit_headroom"] != "150000.00" {
		t.Fatal("near-limit marker", nm)
	}
	if got[inLimit]["markers"].(map[string]interface{})["status_limit"] != true {
		t.Fatal("status limit marker", got[inLimit])
	}
	if code := request("ME-LAST"); code != 201 {
		t.Fatal("card in «Лимит» rejected on the last day", code)
	}
	// A response registry for that card still matches after the status stays «Лимит».
	tx, err := a.tx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if resolved, err := a.resolveCard(tx, "333333******0002", false); err != nil || resolved != inLimit {
		t.Fatal("registry did not match card in «Лимит»", resolved, err)
	}
}

// Regression 19.12.2026: withdrawals missing from the ledger left a phantom
// balance, so the form understated the headroom of cards 6817 and 5064.
func TestHeadroomUsesReportedBalanceAndOpenRequests(t *testing.T) {
	a := testApp(t)
	chief, merchant, _, _ := fixtures(t, a)
	loc, _ := time.LoadLocation("Europe/Moscow")
	local := time.Now().In(loc)
	// A fixed mid-month clock keeps every event inside one month and one week.
	now := time.Date(local.Year(), local.Month(), 15, 12, 0, 0, 0, loc)
	appNow = func() time.Time { return now }
	t.Cleanup(func() { appNow = time.Now })
	exec := func(q string, args ...interface{}) {
		t.Helper()
		if _, err := a.db.Exec(q, args...); err != nil {
			t.Fatal(q, err)
		}
	}
	bank := id()
	exec("INSERT INTO banks(id,code,name,withdrawal_limit_cents) VALUES($1,'FACT','Банк факта',100000000)", bank)
	n := 0
	card := func(physical interface{}) string {
		t.Helper()
		n++
		cardID, last4 := id(), strings.Repeat("0", 4-len(itoa(n)))+itoa(n)
		exec("INSERT INTO cards(id,bank_id,owner_label,mask,last4,physical_card_id) VALUES($1,$2,'Синтетика',$3,$4,$5)", cardID, bank, "444444******"+last4, last4, physical)
		if err := savePAN(cardID, "444444000000"+last4); err != nil {
			t.Fatal(err)
		}
		return cardID
	}
	post := func(cardID, event, side string, rubles int64, occurred, posted time.Time, reversalOf interface{}) string {
		t.Helper()
		entry := id()
		exec("INSERT INTO journal_entries(id,event_type,event_id,occurred_at,recognition_at,posted_at,actor_id,idempotency_key,reversal_of) VALUES($1::uuid,$2,$1::uuid,$3,$3,$4,$5,$6,$7)", entry, event, occurred, posted, chief.ID, "fact-"+entry, reversalOf)
		other := map[string]string{"debit": "credit", "credit": "debit"}[side]
		exec("INSERT INTO postings(id,entry_id,account,side,amount_cents,card_id) VALUES($1,$3,'1100',$4,$5,$6),($2,$3,'3100',$7,$5,NULL)", id(), id(), entry, side, rubles*100, cardID, other)
		return entry
	}
	observe := func(cardID string, rubles int64, at time.Time) {
		t.Helper()
		exec("INSERT INTO observations(id,card_id,observed_cents,observed_at,reporter_id,source) VALUES($1,$2,$3,$4,$5,'test')", id(), cardID, rubles*100, at, chief.ID)
	}
	day := func(d, hour int) time.Time { return time.Date(now.Year(), now.Month(), d, hour, 0, 0, 0, loc) }
	lastMonth := now.AddDate(0, -1, 0)
	// Every card gets 145 000 of unrecorded past withdrawals and 600 000 withdrawn this month.
	base := func(cardID string) {
		t.Helper()
		post(cardID, "registry", "debit", 745000, lastMonth, lastMonth, nil)
		post(cardID, "withdrawal", "credit", 600000, day(10, 12), day(10, 12), nil)
	}

	ledgerOnly := card(nil)
	base(ledgerOnly)
	reported := card(nil)
	base(reported)
	observe(reported, 90000, day(9, 12)) // an older report must not win
	observe(reported, 1000, day(10, 12))
	// A correction of an entry older than the report changes the ledger, not the card.
	corrected := card(nil)
	base(corrected)
	wrong := post(corrected, "expense", "credit", 5000, lastMonth, lastMonth, nil)
	observe(corrected, 1000, day(10, 12))
	post(corrected, "reversal", "debit", 5000, day(12, 12), day(12, 12), wrong)
	// Money received and partly spent after the report is added to it.
	moved := card(nil)
	base(moved)
	observe(moved, 1000, day(10, 12))
	post(moved, "registry", "debit", 240000, day(12, 0), day(12, 18), nil)
	post(moved, "expense", "credit", 500, day(12, 19), day(12, 19), nil)
	// Registries are dated by midnight: same day, posted before the report means
	// it is already included; posted after the report means it is not.
	sameDayBefore := card(nil)
	base(sameDayBefore)
	post(sameDayBefore, "registry", "debit", 240000, day(12, 0), day(12, 10), nil)
	observe(sameDayBefore, 241000, day(12, 19))
	sameDayAfter := card(nil)
	base(sameDayAfter)
	observe(sameDayAfter, 1000, day(12, 3))
	post(sameDayAfter, "registry", "debit", 240000, day(12, 0), day(12, 18), nil)
	// A late registry for an earlier day is already inside the report.
	lateRegistry := card(nil)
	base(lateRegistry)
	observe(lateRegistry, 1000, day(12, 3))
	post(lateRegistry, "registry", "debit", 240000, day(11, 0), day(12, 18), nil)
	// A virtual card shares the plastic card's bank account and its report.
	plastic := card(nil)
	base(plastic)
	virtual := card(plastic)
	observe(virtual, 1000, day(10, 12))
	requested, oldRequest := card(nil), card(nil)
	contact := id()
	exec("INSERT INTO payment_contacts(id,full_name,phone,created_by) VALUES($1,'Синтетический Контакт','+79990000003',$2)", contact, chief.ID)
	for _, r := range []struct {
		card string
		at   time.Time
	}{{requested, day(14, 12)}, {oldRequest, day(3, 12)}} {
		base(r.card)
		observe(r.card, 1000, day(10, 12))
		ref := "FACT-" + r.card
		if code, out := req(t, a.createPaymentRequest, chief, M{"external_ref": ref, "mode": "cards", "merchant_id": merchant, "rows": []M{{"card_id": r.card, "contact_id": contact}}}); code != 201 {
			t.Fatal(code, out)
		}
		exec("UPDATE payment_requests SET created_at=$1 WHERE external_ref=$2", r.at, ref)
	}

	w := httptest.NewRecorder()
	a.requestCardStats(w, httptest.NewRequest(http.MethodGet, "/api/payment-request/card-stats", nil), chief)
	var stats struct{ Markers map[string]M }
	if err := json.Unmarshal(w.Body.Bytes(), &stats); err != nil || w.Code != 200 {
		t.Fatal(w.Code, err, w.Body.String())
	}
	for _, c := range []struct {
		name, card, headroom, reserved string
		blocked                        bool
	}{
		{"no report: ledger balance", ledgerOnly, "255000.00", "0.00", false},
		{"report replaces ledger balance", reported, "399000.00", "0.00", false},
		{"old entry reversed after report", corrected, "399000.00", "0.00", false},
		{"movements after report", moved, "159500.00", "0.00", true},
		{"same-day registry already reported", sameDayBefore, "159000.00", "0.00", true},
		{"same-day registry after report", sameDayAfter, "159000.00", "0.00", true},
		{"late registry already reported", lateRegistry, "399000.00", "0.00", false},
		{"plastic uses group report", plastic, "399000.00", "0.00", false},
		{"virtual uses group report", virtual, "399000.00", "0.00", false},
		{"open request reserves a payment", requested, "399000.00", "250000.00", true},
		{"abandoned request reserves nothing", oldRequest, "399000.00", "0.00", false},
	} {
		m := stats.Markers[c.card]
		if m["limit_headroom"] != c.headroom || m["limit_reserved"] != c.reserved || m["limit_blocked"] != c.blocked {
			t.Errorf("%s: %v", c.name, m)
		}
	}
}
