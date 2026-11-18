package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTelegramSalaryParsing(t *testing.T) {
	for _, input := range []string{"", "50000", "0 comment", "-1 comment", "1.001 comment", "92233720368548к comment", "abc comment"} {
		if _, err := telegramSalary(input, "author"); err == nil {
			t.Fatalf("accepted %q", input)
		}
	}
	p, err := telegramSalary("50000,01  За сентябрь; премия\nИван", "author")
	if err != nil || p["amount_cents"] != int64(5000001) || p["source_id"] != "author" || p["comment"] != "За сентябрь; премия\nИван" {
		t.Fatal(p, err)
	}
}

func TestTelegramSalaryBatchParsing(t *testing.T) {
	items, total, err := telegramParseSalaries("зп 20,01 Первая; премия\r\n\r\n ЗП 10 Вторая", "author")
	if err != nil || total != 3001 || len(items) != 2 || items[0]["comment"] != "Первая; премия" || items[1]["comment"] != "Вторая" {
		t.Fatal(items, total, err)
	}
	for _, tc := range []struct{ input, want string }{
		{"зп 1 Первая\n\n2 Вторая", "Строка 3"},
		{"зп 1 Первая\nзп 2", "Строка 2"},
		{"зп\nзп 1 Вторая", "Строка 1"},
		{"зп 92233720368547,75к Первая\nзп 10 Вторая", "общая сумма зарплат слишком велика"},
		{strings.Repeat("зп 1 Комментарий\n", telegramBatchLimit+1), "не более 20"},
	} {
		items, total, err := telegramParseSalaries(tc.input, "author")
		if err == nil || !strings.Contains(err.Error(), tc.want) || items != nil || total != 0 {
			t.Fatalf("expected %q, got items=%v total=%d error=%v", tc.want, items, total, err)
		}
	}
}

func TestTelegramSalaryCash(t *testing.T) {
	for _, name := range []string{"collector", "operator", "chief", "collector_batch"} {
		t.Run(name, func(t *testing.T) {
			role := strings.TrimSuffix(name, "_batch")
			batch := name == "collector_batch"
			a := testApp(t)
			chief, _, _, card := fixtures(t, a)
			_, author, custodian, fake := telegramFixture(t, a, card)
			account := "1200"
			if role != "collector" {
				if role == "chief" {
					if err := a.db.QueryRow("SELECT id FROM custodians WHERE kind='chief'").Scan(&custodian); err != nil {
						t.Fatal(err)
					}
					account = "1210"
				} else {
					custodian = id()
					if _, err := a.db.Exec("INSERT INTO custodians(id,name,kind) VALUES($1,'Test operator','operator')", custodian); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := a.db.Exec("UPDATE users SET role=$1,custodian_id=$2 WHERE id=$3", role, custodian, author.ID); err != nil {
					t.Fatal(err)
				}
			}
			tx, err := a.tx()
			if err != nil {
				t.Fatal(err)
			}
			_, err = put(tx, "test_funding", id(), id(), chief.ID, time.Now(), time.Now(), []Posting{{Account: account, Side: "debit", Amount: 6000000, Custodian: custodian}, {Account: "3100", Side: "credit", Amount: 6000000}}, "")
			if err != nil {
				tx.Rollback()
				t.Fatal(err)
			}
			if err = tx.Commit(); err != nil {
				t.Fatal(err)
			}
			cash := func(want int64) {
				t.Helper()
				var got int64
				if err := a.db.QueryRow("SELECT COALESCE(SUM(CASE WHEN side='debit' THEN amount_cents ELSE -amount_cents END),0) FROM postings WHERE account=$1 AND custodian_id=$2", account, custodian).Scan(&got); err != nil || got != want {
					t.Fatal("cash", got, want, err)
				}
			}
			send := func(update M) {
				t.Helper()
				if status := telegramRequest(t, a, update); status != 200 {
					t.Fatal(status)
				}
			}
			input := "зп 50000 За сентябрь"
			comment, count := "За сентябрь", 1
			insufficient := "зп 10001 Не хватает"
			altered := "ЗП 1 Проверка источника"
			alteredIndex := "0"
			if batch {
				input = "зп 30000,01 За сентябрь\nзп 19999,99 За октябрь"
				comment, count = "", 2
				insufficient = "зп 5000 Первая\nзп 5001 Вторая"
				altered = "зп 1 Проверка\nзп 1 Проверка источника"
				alteredIndex = "1"
				send(telegramMessageUpdate(7100, 555, "зп 1 Первая\nзп 2"))
				var drafts int
				if err = a.db.QueryRow("SELECT count(*) FROM drafts WHERE idempotency_key='telegram:7100'").Scan(&drafts); err != nil || drafts != 0 || !fake.contains("Строка 2") {
					t.Fatal("invalid batch created a draft or failed to report the row", drafts, err)
				}
				send(telegramMessageUpdate(7110, 555, "зп 1 "+strings.Repeat("а", 4010)+"\nзп 2 Вторая"))
				if err = a.db.QueryRow("SELECT count(*) FROM drafts WHERE idempotency_key='telegram:7110'").Scan(&drafts); err != nil || drafts != 0 || !fake.contains("Предпросмотр не помещается") {
					t.Fatal("oversized preview created a draft or failed to explain the limit", drafts, err)
				}
			}
			send(telegramMessageUpdate(7101, 555, input))
			var draftID string
			if err = a.db.QueryRow("SELECT id FROM drafts WHERE idempotency_key='telegram:7101' AND kind='expense' AND COALESCE(payload->>'comment','')=$1 AND jsonb_array_length(payload->'expense_items')=$2 AND payload->>'telegram_raw'=$3", comment, count, input).Scan(&draftID); err != nil {
				t.Fatal(err)
			}
			if !fake.contains("Источник: наличные автора") {
				t.Fatal("salary preview missing")
			}
			if batch && !fake.contains("1. 30 000,01 ₽ · За сентябрь\n2. 19 999,99 ₽ · За октябрь\n\nИтого: 50 000 ₽") {
				t.Fatal("batch preview missing individual amounts, comments, or total")
			}
			cash(6000000)
			send(telegramMessageUpdate(7101, 555, input))
			send(telegramButtonUpdate(7102, 556, "confirm", draftID))
			cash(6000000)
			send(telegramButtonUpdate(7103, 555, "confirm", draftID))
			cash(1000000)
			send(telegramButtonUpdate(7104, 555, "confirm", draftID))
			cash(1000000)
			if !fake.contains("Баланс: 10 000 ₽") {
				t.Fatal("salary final omitted remaining cash")
			}
			var debit, credit int64
			var entries, postings int
			if err = a.db.QueryRow("SELECT COALESCE(SUM(amount_cents) FILTER (WHERE side='debit' AND account='5100' AND category='salary'),0),COALESCE(SUM(amount_cents) FILTER (WHERE side='credit' AND account=$2 AND custodian_id=$3),0),count(DISTINCT entry_id),count(*) FROM postings WHERE entry_id IN (SELECT id FROM journal_entries WHERE event_id=$1)", draftID, account, custodian).Scan(&debit, &credit, &entries, &postings); err != nil || debit != 5000000 || credit != debit || entries != 1 || postings != count*2 {
				t.Fatal(debit, credit, entries, postings, err)
			}
			reportCheck := func(expenses, profit string) {
				t.Helper()
				w := httptest.NewRecorder()
				a.report(w, httptest.NewRequest(http.MethodGet, "/api/report", nil), chief)
				var report M
				if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil || w.Code != 200 {
					t.Fatal(w.Code, err)
				}
				summary, ok := report["summary"].(map[string]interface{})
				if !ok || summary["expenses"] != expenses || summary["profit"] != profit || summary["merchant_payable"] != "0.00" || summary["balance_difference"] != "0.00" {
					t.Fatal("salary report disagrees with ledger", report)
				}
			}
			reportCheck("50000.00", "-50000.00")
			send(telegramMessageUpdate(7105, 555, insufficient))
			var insufficientID string
			if err = a.db.QueryRow("SELECT id FROM drafts WHERE idempotency_key='telegram:7105'").Scan(&insufficientID); err != nil {
				t.Fatal(err)
			}
			send(telegramButtonUpdate(7106, 555, "confirm", insufficientID))
			cash(1000000)
			if !fake.contains("недостаточно денег") {
				t.Fatal("insufficient cash not rejected")
			}
			send(telegramButtonUpdate(7107, 555, "reject", insufficientID))
			cash(1000000)
			if code, out := req(t, a.reverseDraft, chief, M{"id": draftID, "reason": "Test salary correction"}); code != 200 {
				t.Fatal(code, out)
			}
			cash(6000000)
			reportCheck("0.00", "0.00")
			// A persisted expense must never debit another person's cash.
			send(telegramMessageUpdate(7108, 555, altered))
			var alteredID string
			if err = a.db.QueryRow("SELECT id FROM drafts WHERE idempotency_key='telegram:7108'").Scan(&alteredID); err != nil {
				t.Fatal(err)
			}
			if _, err = a.db.Exec("UPDATE drafts SET payload=jsonb_set(payload,ARRAY['expense_items',$3,'source_id'],to_jsonb($1::text)) WHERE id=$2", id(), alteredID, alteredIndex); err != nil {
				t.Fatal(err)
			}
			send(telegramButtonUpdate(7109, 555, "confirm", alteredID))
			cash(6000000)
			if !fake.contains("Источник или категория") {
				t.Fatal("tampered source accepted")
			}
		})
	}
}
