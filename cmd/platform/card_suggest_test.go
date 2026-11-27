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
		return cardID
	}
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
