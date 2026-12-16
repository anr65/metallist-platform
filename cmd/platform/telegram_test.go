package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeTelegram struct {
	mu    sync.Mutex
	calls []M
}

const telegramTestGroup int64 = -100777000111

func TestTelegramObservedAmount(t *testing.T) {
	tests := []struct {
		input string
		want  int64
		valid bool
	}{
		{"139к", 13_900_000, true},
		{"95k", 9_500_000, true},
		{"1,5к", 150_000, true},
		{"200", 20_000, true},
		{"0к", 0, true},
		{"0", 0, true},
		{"-1к", 0, false},
		{"92233720368548к", 0, false},
		{"abcк", 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := telegramObservedAmount(tt.input)
			if (err == nil) != tt.valid || (tt.valid && got != tt.want) {
				t.Fatalf("telegramObservedAmount(%q) = %d, %v; want %d, valid=%v", tt.input, got, err, tt.want, tt.valid)
			}
		})
	}
}

func TestTelegramBankFeeCategoryUsesKomsa(t *testing.T) {
	if category, err := telegramCategory("комса"); err != nil || category != "bank_fee" {
		t.Fatalf("комса category = %q, %v", category, err)
	}
	if _, err := telegramCategory("банк. комиссия"); err == nil {
		t.Fatal("obsolete bank-fee spelling was accepted")
	}
}

func telegramFixture(t *testing.T, a *App, card string) (User, User, string, *fakeTelegram) {
	t.Helper()
	fake := &fakeTelegram{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body M
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("invalid Telegram API body")
		}
		body["method"] = strings.TrimPrefix(r.URL.Path, "/botsynthetic:token/")
		fake.mu.Lock()
		fake.calls = append(fake.calls, body)
		sentID := len(fake.calls) + 1000
		fake.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(fmt.Sprintf(`{"ok":true,"result":{"message_id":%d}}`, sentID)))
	}))
	t.Cleanup(server.Close)
	file := t.TempDir() + "/telegram-token"
	if e := os.WriteFile(file, []byte("synthetic:token"), 0600); e != nil {
		t.Fatal(e)
	}
	t.Setenv("TELEGRAM_BOT_TOKEN_FILE", file)
	t.Setenv("TELEGRAM_WEBHOOK_SECRET", "synthetic-secret")
	t.Setenv("TELEGRAM_API_BASE", server.URL)
	t.Setenv("TELEGRAM_ALLOWED_CHAT_ID", "-100777000111")
	admin := User{ID: id(), Login: "sysadmin", Role: "sysadmin"}
	collector := User{ID: id(), Login: "collector", Role: "collector"}
	if _, e := a.db.Exec("INSERT INTO users(id,login,name,role,password_hash) VALUES($1,'sysadmin','Admin','sysadmin','x'),($2,'collector','Сборщик','collector','x')", admin.ID, collector.ID); e != nil {
		t.Fatal(e)
	}
	var custodian string
	if e := a.db.QueryRow("SELECT id FROM custodians WHERE kind='collector'").Scan(&custodian); e != nil {
		t.Fatal(e)
	}
	if status, _ := req(t, a.linkTelegram, admin, M{"user_id": collector.ID, "custodian_id": custodian, "telegram_id": "555"}); status != 200 {
		t.Fatal("Telegram link failed", status)
	}
	return admin, collector, custodian, fake
}

func telegramRequest(t *testing.T, a *App, update M) int {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/telegram/webhook", strings.NewReader(string(encode(update))))
	r.Header.Set("X-Telegram-Bot-Api-Secret-Token", "synthetic-secret")
	a.telegram(w, r)
	return w.Code
}

func telegramMessageUpdate(updateID int64, telegramID int64, text string) M {
	return telegramMessageUpdateInChat(updateID, telegramID, telegramTestGroup, "supergroup", text)
}

func telegramMessageUpdateInChat(updateID, telegramID, chatID int64, chatType, text string) M {
	return M{"update_id": updateID, "message": M{"message_id": updateID, "text": text, "chat": M{"id": chatID, "type": chatType}, "from": M{"id": telegramID}}}
}

func telegramButtonUpdate(updateID int64, telegramID int64, action, draftID string) M {
	return M{"update_id": updateID, "callback_query": M{"id": "synthetic-callback", "data": action + ":" + draftID, "from": M{"id": telegramID}, "message": M{"message_id": int64(500), "chat": M{"id": telegramTestGroup, "type": "supergroup"}}}}
}

func TestTelegramCollectorTransfer(t *testing.T) {
	a := testApp(t)
	reset(t, a)
	_, _, _, card := fixtures(t, a)
	_, sender, from, fake := telegramFixture(t, a, card)
	to := id()
	recipient := User{ID: id(), Role: "collector"}
	if _, e := a.db.Exec("INSERT INTO custodians(id,name,kind) VALUES($1,'Получатель','collector')", to); e != nil {
		t.Fatal(e)
	}
	if _, e := a.db.Exec("INSERT INTO users(id,login,name,role,password_hash,telegram_id,custodian_id) VALUES($1,'recipient','Получатель','collector','x',556,$2)", recipient.ID, to); e != nil {
		t.Fatal(e)
	}
	tx, e := a.tx()
	if e != nil {
		t.Fatal(e)
	}
	if _, e = put(tx, "test_funding", id(), "transfer-funding-"+id(), sender.ID, time.Now(), time.Now(), []Posting{{Account: "1200", Side: "debit", Amount: 10000, Custodian: from}, {Account: "3100", Side: "credit", Amount: 10000}}, ""); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(3101, 555, "/transfer")); code != 200 || !fake.contains("Выберите получателя") {
		t.Fatal("recipient selection unavailable", code, fake.calls)
	}
	dialog := transferDialogForTest(t, a, sender, from)
	if code := telegramRequest(t, a, telegramButtonUpdate(3199, 555, "tr", dialog.Token+":0")); code != 200 || !fake.contains("Текущий баланс наличных") {
		t.Fatal("amount selection unavailable", code)
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(3102, 555, "50,00")); code != 200 || !fake.contains("Подтвердите перевод наличных") {
		t.Fatal("transfer preview unavailable", code)
	}
	var draftID, status string
	if e := a.db.QueryRow("SELECT id,status FROM drafts WHERE idempotency_key='telegram:3102'").Scan(&draftID, &status); e != nil || status != "draft" {
		t.Fatal("transfer draft missing", e, status)
	}
	if code := telegramRequest(t, a, telegramButtonUpdate(3103, 556, "confirm", draftID)); code != 200 {
		t.Fatal("recipient callback failed", code)
	}
	var entries int
	if e := a.db.QueryRow("SELECT count(*) FROM journal_entries WHERE event_type='transfer' AND event_id=$1", draftID).Scan(&entries); e != nil || entries != 0 {
		t.Fatal("recipient confirmed someone else's transfer", entries, e)
	}
	if code := telegramRequest(t, a, telegramButtonUpdate(3104, 555, "confirm", draftID)); code != 200 {
		t.Fatal("sender confirmation failed", code)
	}
	if code := telegramRequest(t, a, telegramButtonUpdate(3105, 555, "confirm", draftID)); code != 200 {
		t.Fatal("sender retry failed", code)
	}
	// Sender confirmation reserves cash without moving it.
	var held int64
	if e := a.db.QueryRow("SELECT amount_cents FROM cash_reservations WHERE draft_id=$1 AND released_at IS NULL", draftID).Scan(&held); e != nil || held != 5000 {
		t.Fatal("reservation missing", held, e)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM journal_entries WHERE event_id=$1", draftID).Scan(&entries); e != nil || entries != 0 {
		t.Fatal("sender posted money", entries, e)
	}
	telegramRequest(t, a, telegramMessageUpdateInChat(3190, 556, 556, "private", "/start"))
	if e := a.deliverTransferNotifications(10); e != nil {
		t.Fatal(e)
	}
	if !fake.contains("Подтвердите фактическое получение наличных") {
		t.Fatal("private request missing")
	}
	telegramRequest(t, a, privateTransferButton(3191, 556, "receive", draftID))
	telegramRequest(t, a, privateTransferButton(3192, 556, "receive", draftID))
	tx, e = a.tx()
	if e != nil {
		t.Fatal(e)
	}
	left, e := balance(tx, "1200", "custodian", from)
	if e != nil {
		t.Fatal(e)
	}
	received, e := balance(tx, "1200", "custodian", to)
	if e != nil {
		t.Fatal(e)
	}
	tx.Rollback()
	if left != 5000 || received != 5000 {
		t.Fatal("transfer balances", left, received)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM journal_entries WHERE event_type='transfer' AND event_id=$1", draftID).Scan(&entries); e != nil || entries != 1 {
		t.Fatal("transfer was duplicated", entries, e)
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(3106, 555, "/transfer 1 60,00")); code != 200 {
		t.Fatal("second preview failed", code)
	}
	var secondID string
	if e := a.db.QueryRow("SELECT id FROM drafts WHERE idempotency_key='telegram:3106'").Scan(&secondID); e != nil {
		t.Fatal(e)
	}
	if code := telegramRequest(t, a, telegramButtonUpdate(3107, 555, "confirm", secondID)); code != 200 {
		t.Fatal("insufficient balance callback failed", code)
	}
	if e := a.db.QueryRow("SELECT status FROM drafts WHERE id=$1", secondID).Scan(&status); e != nil || status != "draft" {
		t.Fatal("insufficient balance transfer posted", status, e)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM journal_entries WHERE event_type='transfer' AND event_id=$1", secondID).Scan(&entries); e != nil || entries != 0 {
		t.Fatal("insufficient balance created entry", entries, e)
	}
}

func (f *fakeTelegram) contains(text string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, call := range f.calls {
		if strings.Contains(str(call, "text"), text) {
			return true
		}
	}
	return false
}

func (f *fakeTelegram) called(method string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, call := range f.calls {
		if str(call, "method") == method {
			return true
		}
	}
	return false
}

func (f *fakeTelegram) call(method string) M {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, call := range f.calls {
		if str(call, "method") == method {
			return call
		}
	}
	return nil
}

func (f *fakeTelegram) hasCommandScope(scopeType string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, call := range f.calls {
		if str(call, "method") != "setMyCommands" {
			continue
		}
		scope, ok := call["scope"].(map[string]interface{})
		if ok && scope["type"] == scopeType {
			return true
		}
	}
	return false
}

func TestTelegramCollectorWithdrawalConfirmationAndRetry(t *testing.T) {
	a := testApp(t)
	chief, _, _, card := fixtures(t, a)
	_, collector, custodian, fake := telegramFixture(t, a, card)
	tx, e := a.tx()
	if e != nil {
		t.Fatal(e)
	}
	_, e = put(tx, "test_funding", id(), "tg-funding-"+id(), chief.ID, time.Now(), time.Now(), []Posting{{Account: "1100", Side: "debit", Amount: 10_050_000, Card: card}, {Account: "3100", Side: "credit", Amount: 10_050_000}}, "")
	if e != nil || tx.Commit() != nil {
		t.Fatal("funding failed", e)
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(1001, 555, "/withdraw@metallist_test_bot 1234 100к/200")); code != 200 {
		t.Fatal(code)
	}
	if !fake.contains("Автор: Сборщик") || !fake.contains("Карта: ****1234") || !fake.contains("Сумма снятия: 100 000 ₽") || !fake.contains("Остаток: 200 ₽") {
		t.Fatal("preview missing exact input")
	}
	var draftID, status string
	if e := a.db.QueryRow("SELECT id,status FROM drafts WHERE idempotency_key='telegram:1001'").Scan(&draftID, &status); e != nil || status != "draft" {
		t.Fatal("preview created money", status, e)
	}
	if code, _ := req(t, a.confirmDraft, chief, M{"id": draftID, "version": "1", "confirm_amount": "100000.00"}); code != 409 {
		t.Fatal("chief bypassed sender confirmation", code)
	}
	otherCustodian, otherUser := id(), id()
	if _, e := a.db.Exec("INSERT INTO custodians(id,name,kind) VALUES($1,'Другой сборщик','collector')", otherCustodian); e != nil {
		t.Fatal(e)
	}
	if _, e := a.db.Exec("INSERT INTO users(id,login,name,role,password_hash,telegram_id,custodian_id) VALUES($1,'other-collector','Другой','collector','x',556,$2)", otherUser, otherCustodian); e != nil {
		t.Fatal(e)
	}
	if code := telegramRequest(t, a, telegramButtonUpdate(1002, 556, "confirm", draftID)); code != 200 {
		t.Fatal(code)
	}
	var before int
	if e := a.db.QueryRow("SELECT count(*) FROM journal_entries WHERE event_id=$1", draftID).Scan(&before); e != nil || before != 0 {
		t.Fatal("another collector confirmed withdrawal", before, e)
	}
	if code := telegramRequest(t, a, telegramButtonUpdate(1003, 555, "confirm", draftID)); code != 200 {
		t.Fatal(code)
	}
	if code := telegramRequest(t, a, telegramButtonUpdate(1004, 555, "confirm", draftID)); code != 200 {
		t.Fatal(code)
	}
	var count int
	if e := a.db.QueryRow("SELECT count(*) FROM journal_entries WHERE event_type='withdrawal' AND event_id=$1", draftID).Scan(&count); e != nil || count != 1 {
		t.Fatal("withdrawal posted twice or missing", count, e)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM observations WHERE source=$1 AND observed_cents=20000 AND reporter_id=$2", "telegram:"+draftID, collector.ID).Scan(&count); e != nil || count != 1 {
		t.Fatal("observation duplicated or missing", count, e)
	}
	var cash, cardBalance int64
	if e := a.db.QueryRow("SELECT COALESCE(SUM(CASE WHEN side='debit' THEN amount_cents ELSE -amount_cents END),0) FROM postings WHERE account='1200' AND custodian_id=$1", custodian).Scan(&cash); e != nil || cash != 10_000_000 {
		t.Fatal("cash credited to wrong person", cash, e)
	}
	if e := a.db.QueryRow("SELECT COALESCE(SUM(CASE WHEN side='debit' THEN amount_cents ELSE -amount_cents END),0) FROM postings WHERE account='1100' AND card_id=$1", card).Scan(&cardBalance); e != nil || cardBalance != 50_000 {
		t.Fatal("card balance wrong", cardBalance, e)
	}
}

func TestTelegramOperatorUsesAllActiveCardsWithFieldRestrictions(t *testing.T) {
	a := testApp(t)
	chief, _, _, card := fixtures(t, a)
	admin, _, _, fake := telegramFixture(t, a, card)
	operator := User{ID: id(), Login: "field-operator", Name: "Операционист", Role: "operator"}
	operatorCustodian := id()
	if _, e := a.db.Exec("INSERT INTO custodians(id,name,kind) VALUES($1,$2,'operator')", operatorCustodian, operator.Name); e != nil {
		t.Fatal(e)
	}
	if _, e := a.db.Exec("INSERT INTO users(id,login,name,role,password_hash) VALUES($1,$2,$3,'operator','x')", operator.ID, operator.Login, operator.Name); e != nil {
		t.Fatal(e)
	}
	if status, _ := req(t, a.linkTelegram, admin, M{"user_id": operator.ID, "custodian_id": operatorCustodian, "telegram_id": "557"}); status != 200 {
		t.Fatal("operator Telegram link failed", status)
	}
	tx, e := a.tx()
	if e != nil {
		t.Fatal(e)
	}
	_, e = put(tx, "test_funding", id(), "tg-operator-funding-"+id(), chief.ID, time.Now(), time.Now(), []Posting{{Account: "1100", Side: "debit", Amount: 1_000_000, Card: card}, {Account: "3100", Side: "credit", Amount: 1_000_000}}, "")
	if e != nil || tx.Commit() != nil {
		t.Fatal("funding failed", e)
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(1051, 557, "/expense 1234 зарплата 230")); code != 200 {
		t.Fatal(code)
	}
	var count int
	if e := a.db.QueryRow("SELECT count(*) FROM drafts WHERE idempotency_key='telegram:1051'").Scan(&count); e != nil || count != 0 || !fake.contains("только расходы «Прогрев» и «Комса»") {
		t.Fatal("operator created forbidden expense", count, e)
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(1052, 557, "/withdraw 1234 1000/0")); code != 200 {
		t.Fatal(code)
	}
	var draftID string
	if e := a.db.QueryRow("SELECT id FROM drafts WHERE idempotency_key='telegram:1052'").Scan(&draftID); e != nil {
		t.Fatal(e)
	}
	if code := telegramRequest(t, a, telegramButtonUpdate(1053, 557, "confirm", draftID)); code != 200 {
		t.Fatal(code)
	}
	var cash int64
	if e := a.db.QueryRow("SELECT COALESCE(SUM(CASE WHEN side='debit' THEN amount_cents ELSE -amount_cents END),0) FROM postings WHERE account='1200' AND custodian_id=$1", operatorCustodian).Scan(&cash); e != nil || cash != 100_000 {
		t.Fatal("operator cash balance wrong", cash, e)
	}
}

func TestTelegramCollectorWithdrawalBatchIsAtomicIdempotentAndReversible(t *testing.T) {
	a := testApp(t)
	chief, _, _, card := fixtures(t, a)
	_, collector, custodian, fake := telegramFixture(t, a, card)
	tx, e := a.tx()
	if e != nil {
		t.Fatal(e)
	}
	_, e = put(tx, "test_funding", id(), "tg-withdrawal-batch-funding-"+id(), chief.ID, time.Now(), time.Now(), []Posting{{Account: "1100", Side: "debit", Amount: 20_000_000, Card: card}, {Account: "3100", Side: "credit", Amount: 20_000_000}}, "")
	if e != nil || tx.Commit() != nil {
		t.Fatal("funding failed", e)
	}
	message := "/withdraw 1234 100к/139к\n1234 50к/95к"
	if code := telegramRequest(t, a, telegramMessageUpdate(1101, 555, message)); code != 200 {
		t.Fatal(code)
	}
	if !fake.contains("Подтвердите снятия и остатки по картам") || !fake.contains("1. ****1234 · снято 100 000 ₽ · остаток 139 000 ₽") || !fake.contains("2. ****1234 · снято 50 000 ₽ · остаток 95 000 ₽") || !fake.contains("Итого снято: 150 000 ₽") {
		t.Fatal("withdrawal batch preview is incomplete")
	}
	var draftID, status string
	if e := a.db.QueryRow("SELECT id,status FROM drafts WHERE idempotency_key='telegram:1101'").Scan(&draftID, &status); e != nil || status != "draft" {
		t.Fatal("withdrawal batch draft missing", status, e)
	}
	var count int
	if e := a.db.QueryRow("SELECT count(*) FROM journal_entries WHERE event_id=$1", draftID).Scan(&count); e != nil || count != 0 {
		t.Fatal("withdrawal preview changed balances", count, e)
	}
	if code := telegramRequest(t, a, telegramButtonUpdate(1102, 555, "confirm", draftID)); code != 200 {
		t.Fatal(code)
	}
	if code := telegramRequest(t, a, telegramButtonUpdate(1103, 555, "confirm", draftID)); code != 200 {
		t.Fatal(code)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM journal_entries WHERE event_type='withdrawal' AND event_id=$1", draftID).Scan(&count); e != nil || count != 1 {
		t.Fatal("withdrawal batch duplicated or missing", count, e)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM postings p JOIN journal_entries j ON p.entry_id=j.id WHERE j.event_id=$1", draftID).Scan(&count); e != nil || count != 4 {
		t.Fatal("withdrawal batch postings count is wrong", count, e)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM observations WHERE source=$1 AND reporter_id=$2", "telegram:"+draftID, collector.ID).Scan(&count); e != nil || count != 2 {
		t.Fatal("withdrawal observations duplicated or missing", count, e)
	}
	var latestObserved int64
	if e := a.db.QueryRow("SELECT observed_cents FROM observations WHERE source=$1 ORDER BY observed_at DESC,id DESC LIMIT 1", "telegram:"+draftID).Scan(&latestObserved); e != nil || latestObserved != 9_500_000 {
		t.Fatal("latest withdrawal observation is wrong", latestObserved, e)
	}
	var cash, cardBalance int64
	if e := a.db.QueryRow("SELECT COALESCE(SUM(CASE WHEN account='1200' AND custodian_id=$1 AND side='debit' THEN amount_cents WHEN account='1200' AND custodian_id=$1 AND side='credit' THEN -amount_cents ELSE 0 END),0),COALESCE(SUM(CASE WHEN account='1100' AND card_id=$2 AND side='debit' THEN amount_cents WHEN account='1100' AND card_id=$2 AND side='credit' THEN -amount_cents ELSE 0 END),0) FROM postings", custodian, card).Scan(&cash, &cardBalance); e != nil || cash != 15_000_000 || cardBalance != 5_000_000 {
		t.Fatal("withdrawal batch balances are wrong", cash, cardBalance, e)
	}
	if !fake.contains("снято 150 000 ₽ · 2 снятия") {
		t.Fatal("withdrawal batch completion message missing")
	}

	// Leave enough cash for every individual line but not for their total. The reversal must still be rejected.
	tx, _ = a.tx()
	spendEntry, e := put(tx, "test_spend", id(), "tg-withdrawal-batch-spend-"+id(), chief.ID, time.Now(), time.Now(), []Posting{{Account: "5100", Side: "debit", Amount: 4_000_000, Category: "warmup"}, {Account: "1200", Side: "credit", Amount: 4_000_000, Custodian: custodian}}, "")
	if e != nil || tx.Commit() != nil {
		t.Fatal("test spend failed", e)
	}
	if code, _ := req(t, a.reverseDraft, chief, M{"id": draftID, "reason": "проверка совокупного остатка"}); code != 409 {
		t.Fatal("batch reversal ignored aggregate cash balance", code)
	}
	tx, _ = a.tx()
	if e = reverse(tx, spendEntry, chief.ID, "reverse-test-spend-"+id()); e != nil || tx.Commit() != nil {
		t.Fatal("test spend reversal failed", e)
	}
	if code, out := req(t, a.reverseDraft, chief, M{"id": draftID, "reason": "исправление пакетного снятия"}); code != 200 {
		t.Fatal("withdrawal batch reversal failed", code, out)
	}
	if e := a.db.QueryRow("SELECT COALESCE(SUM(CASE WHEN account='1200' AND custodian_id=$1 AND side='debit' THEN amount_cents WHEN account='1200' AND custodian_id=$1 AND side='credit' THEN -amount_cents ELSE 0 END),0),COALESCE(SUM(CASE WHEN account='1100' AND card_id=$2 AND side='debit' THEN amount_cents WHEN account='1100' AND card_id=$2 AND side='credit' THEN -amount_cents ELSE 0 END),0) FROM postings", custodian, card).Scan(&cash, &cardBalance); e != nil || cash != 0 || cardBalance != 20_000_000 {
		t.Fatal("withdrawal batch reversal did not restore balances", cash, cardBalance, e)
	}
}

func TestTelegramWithdrawalBatchRejectsInvalidAndAllowsNegativeCardBalance(t *testing.T) {
	a := testApp(t)
	_, _, _, card := fixtures(t, a)
	_, _, _, fake := telegramFixture(t, a, card)
	if code := telegramRequest(t, a, telegramMessageUpdate(1201, 555, "/withdraw 1234 10/20\n1234 неверно")); code != 200 {
		t.Fatal(code)
	}
	var count int
	if e := a.db.QueryRow("SELECT count(*) FROM drafts WHERE idempotency_key='telegram:1201'").Scan(&count); e != nil || count != 0 || !fake.contains("Строка 2") {
		t.Fatal("invalid withdrawal item did not reject whole batch", count, e)
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(1202, 555, "/withdraw 1234 600/100\n1234 500/50")); code != 200 {
		t.Fatal(code)
	}
	var draftID string
	if e := a.db.QueryRow("SELECT id FROM drafts WHERE idempotency_key='telegram:1202'").Scan(&draftID); e != nil {
		t.Fatal(e)
	}
	if code := telegramRequest(t, a, telegramButtonUpdate(1203, 555, "confirm", draftID)); code != 200 {
		t.Fatal(code)
	}
	if code := telegramRequest(t, a, telegramButtonUpdate(1204, 555, "confirm", draftID)); code != 200 {
		t.Fatal(code)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM journal_entries WHERE event_id=$1", draftID).Scan(&count); e != nil || count != 1 {
		t.Fatal("zero-balance withdrawal batch was not posted exactly once", count, e)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM observations WHERE source=$1", "telegram:"+draftID).Scan(&count); e != nil || count != 2 {
		t.Fatal("withdrawal observations missing or duplicated", count, e)
	}
	var balance int64
	if e := a.db.QueryRow("SELECT COALESCE(SUM(CASE WHEN side='debit' THEN amount_cents ELSE -amount_cents END),0) FROM postings WHERE account='1100' AND card_id=$1", card).Scan(&balance); e != nil || balance != -110_000 {
		t.Fatal("withdrawal did not produce expected negative card balance", balance, e)
	}
}

func TestTelegramCollectorExpensePermissionsAndRejection(t *testing.T) {
	a := testApp(t)
	chief, _, _, card := fixtures(t, a)
	_, _, _, fake := telegramFixture(t, a, card)
	tx, _ := a.tx()
	_, e := put(tx, "test_funding", id(), "tg-expense-funding-"+id(), chief.ID, time.Now(), time.Now(), []Posting{{Account: "1100", Side: "debit", Amount: 100_000, Card: card}, {Account: "3100", Side: "credit", Amount: 100_000}}, "")
	if e != nil || tx.Commit() != nil {
		t.Fatal(e)
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(2001, 555, "/expense 1234 зарплата 230")); code != 200 {
		t.Fatal(code)
	}
	var updateMetadata string
	if e := a.db.QueryRow("SELECT raw_update::text FROM telegram_updates WHERE update_id=2001").Scan(&updateMetadata); e != nil || strings.Contains(updateMetadata, "зарплата") {
		t.Fatal("arbitrary Telegram text persisted", e)
	}
	var count int
	_ = a.db.QueryRow("SELECT count(*) FROM drafts WHERE idempotency_key='telegram:2001'").Scan(&count)
	if count != 0 || !fake.contains("только расходы «Прогрев» и «Комса»") {
		t.Fatal("collector created forbidden expense")
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(2002, 555, "/expense 1234 прогрев 230")); code != 200 {
		t.Fatal(code)
	}
	var draftID string
	if e := a.db.QueryRow("SELECT id FROM drafts WHERE idempotency_key='telegram:2002'").Scan(&draftID); e != nil || !fake.contains("Категория: Прогрев") {
		t.Fatal("expense preview missing", e)
	}
	if code := telegramRequest(t, a, telegramButtonUpdate(2003, 555, "reject", draftID)); code != 200 {
		t.Fatal(code)
	}
	_ = a.db.QueryRow("SELECT count(*) FROM journal_entries WHERE event_id=$1", draftID).Scan(&count)
	if count != 0 {
		t.Fatal("rejected expense posted")
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(2004, 555, "/expense")); code != 200 || !fake.contains("Введите расходы по одному в строке") {
		t.Fatal("command menu follow-up missing")
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(2005, 555, "1234 комса 25,50")); code != 200 {
		t.Fatal(code)
	}
	if e := a.db.QueryRow("SELECT id FROM drafts WHERE idempotency_key='telegram:2005'").Scan(&draftID); e != nil || !fake.contains("Категория: Банк. Комиссия") {
		t.Fatal("bank fee preview missing", e)
	}
	if code := telegramRequest(t, a, telegramButtonUpdate(2006, 555, "confirm", draftID)); code != 200 {
		t.Fatal(code)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM postings p JOIN journal_entries j ON p.entry_id=j.id WHERE j.event_id=$1 AND p.account='5300' AND p.side='debit' AND p.amount_cents=2550", draftID).Scan(&count); e != nil || count != 1 {
		t.Fatal("bank fee posted incorrectly", count, e)
	}
}

func TestTelegramCollectorExpenseBatchIsAtomicAndIdempotent(t *testing.T) {
	a := testApp(t)
	chief, _, _, card := fixtures(t, a)
	_, _, _, fake := telegramFixture(t, a, card)
	tx, _ := a.tx()
	_, e := put(tx, "test_funding", id(), "tg-expense-batch-funding-"+id(), chief.ID, time.Now(), time.Now(), []Posting{{Account: "1100", Side: "debit", Amount: 100_000, Card: card}, {Account: "3100", Side: "credit", Amount: 100_000}}, "")
	if e != nil || tx.Commit() != nil {
		t.Fatal(e)
	}
	message := "/expense 1234 прогрев 230\n1234 комса 25,50"
	if code := telegramRequest(t, a, telegramMessageUpdate(2101, 555, message)); code != 200 {
		t.Fatal(code)
	}
	if !fake.contains("Подтвердите расходы по картам") || !fake.contains("1. ****1234 · Прогрев · 230 ₽") || !fake.contains("2. ****1234 · Банк. Комиссия · 25,50 ₽") || !fake.contains("Итого: 255,50 ₽") {
		t.Fatal("batch preview is incomplete")
	}
	var draftID, status string
	if e := a.db.QueryRow("SELECT id,status FROM drafts WHERE idempotency_key='telegram:2101'").Scan(&draftID, &status); e != nil || status != "draft" {
		t.Fatal("batch draft missing", status, e)
	}
	var count int
	if e := a.db.QueryRow("SELECT count(*) FROM journal_entries WHERE event_id=$1", draftID).Scan(&count); e != nil || count != 0 {
		t.Fatal("preview changed balances", count, e)
	}
	if code := telegramRequest(t, a, telegramButtonUpdate(2102, 555, "confirm", draftID)); code != 200 {
		t.Fatal(code)
	}
	if code := telegramRequest(t, a, telegramButtonUpdate(2103, 555, "confirm", draftID)); code != 200 {
		t.Fatal(code)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM journal_entries WHERE event_type='expense' AND event_id=$1", draftID).Scan(&count); e != nil || count != 1 {
		t.Fatal("batch journal duplicated or missing", count, e)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM postings p JOIN journal_entries j ON p.entry_id=j.id WHERE j.event_id=$1", draftID).Scan(&count); e != nil || count != 4 {
		t.Fatal("batch postings count is wrong", count, e)
	}
	var warmup, bankFee, cardCredit int64
	if e := a.db.QueryRow("SELECT COALESCE(SUM(CASE WHEN p.account='5100' AND p.category='warmup' AND p.side='debit' THEN p.amount_cents ELSE 0 END),0),COALESCE(SUM(CASE WHEN p.account='5300' AND p.category='bank_fee' AND p.side='debit' THEN p.amount_cents ELSE 0 END),0),COALESCE(SUM(CASE WHEN p.account='1100' AND p.card_id=$2 AND p.side='credit' THEN p.amount_cents ELSE 0 END),0) FROM postings p JOIN journal_entries j ON p.entry_id=j.id WHERE j.event_id=$1", draftID, card).Scan(&warmup, &bankFee, &cardCredit); e != nil || warmup != 23_000 || bankFee != 2_550 || cardCredit != 25_550 {
		t.Fatal("batch amounts are wrong", warmup, bankFee, cardCredit, e)
	}
	if !fake.contains("расходы: 2 · 255,50 ₽") {
		t.Fatal("batch completion message missing")
	}
	if code, out := req(t, a.reverseDraft, chief, M{"id": draftID, "reason": "исправление пакетного расхода"}); code != 200 {
		t.Fatal("batch reversal failed", code, out)
	}
	var cardBalance, expenseBalance int64
	if e := a.db.QueryRow("SELECT COALESCE(SUM(CASE WHEN account='1100' AND card_id=$1 AND side='debit' THEN amount_cents WHEN account='1100' AND card_id=$1 AND side='credit' THEN -amount_cents ELSE 0 END),0),COALESCE(SUM(CASE WHEN account IN ('5100','5300') AND side='debit' THEN amount_cents WHEN account IN ('5100','5300') AND side='credit' THEN -amount_cents ELSE 0 END),0) FROM postings", card).Scan(&cardBalance, &expenseBalance); e != nil || cardBalance != 100_000 || expenseBalance != 0 {
		t.Fatal("batch reversal did not restore balances", cardBalance, expenseBalance, e)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM journal_entries WHERE reversal_of=(SELECT id FROM journal_entries WHERE event_id=$1 AND event_type='expense')", draftID).Scan(&count); e != nil || count != 1 {
		t.Fatal("batch reversal missing or duplicated", count, e)
	}
}

func TestTelegramExpenseBatchRejectsInvalidAndAllowsNegativeCardBalance(t *testing.T) {
	a := testApp(t)
	_, _, _, card := fixtures(t, a)
	_, _, _, fake := telegramFixture(t, a, card)
	if code := telegramRequest(t, a, telegramMessageUpdate(2201, 555, "/expense 1234 прогрев 10; 1234 зарплата 20")); code != 200 {
		t.Fatal(code)
	}
	var count int
	if e := a.db.QueryRow("SELECT count(*) FROM drafts WHERE idempotency_key='telegram:2201'").Scan(&count); e != nil || count != 0 || !fake.contains("Строка 2") {
		t.Fatal("invalid item did not reject whole batch", count, e)
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(2202, 555, "/expense 1234 прогрев 600; 1234 комса 500")); code != 200 {
		t.Fatal(code)
	}
	var draftID string
	if e := a.db.QueryRow("SELECT id FROM drafts WHERE idempotency_key='telegram:2202'").Scan(&draftID); e != nil {
		t.Fatal(e)
	}
	if code := telegramRequest(t, a, telegramButtonUpdate(2203, 555, "confirm", draftID)); code != 200 {
		t.Fatal(code)
	}
	if code := telegramRequest(t, a, telegramButtonUpdate(2204, 555, "confirm", draftID)); code != 200 {
		t.Fatal(code)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM journal_entries WHERE event_id=$1", draftID).Scan(&count); e != nil || count != 1 {
		t.Fatal("zero-balance expense batch was not posted exactly once", count, e)
	}
	var status string
	if e := a.db.QueryRow("SELECT status FROM drafts WHERE id=$1", draftID).Scan(&status); e != nil || status != "posted" {
		t.Fatal("confirmed expense batch status is wrong", status, e)
	}
	var balance int64
	if e := a.db.QueryRow("SELECT COALESCE(SUM(CASE WHEN side='debit' THEN amount_cents ELSE -amount_cents END),0) FROM postings WHERE account='1100' AND card_id=$1", card).Scan(&balance); e != nil || balance != -110_000 {
		t.Fatal("expense did not produce expected negative card balance", balance, e)
	}
}

func TestTelegramCardCollisionAndSensitiveInput(t *testing.T) {
	a := testApp(t)
	_, _, _, card := fixtures(t, a)
	_, _, _, fake := telegramFixture(t, a, card)
	bank, second := id(), id()
	if _, e := a.db.Exec("INSERT INTO banks(id,code,name) VALUES($1,'SECOND','Учебный банк 2')", bank); e != nil {
		t.Fatal(e)
	}
	if _, e := a.db.Exec("INSERT INTO cards(id,bank_id,owner_label,mask,last4) VALUES($1,$2,'Вымышленный владелец','999999******1234','1234')", second, bank); e != nil {
		t.Fatal(e)
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(3001, 555, "/withdraw 1234 100к/200")); code != 200 {
		t.Fatal(code)
	}
	if !fake.contains("неоднозначны") {
		t.Fatal("collision was not rejected")
	}
	var count int
	if e := a.db.QueryRow("SELECT count(*) FROM drafts WHERE idempotency_key='telegram:3001'").Scan(&count); e != nil || count != 0 {
		t.Fatal("ambiguous card created draft", count, e)
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(3002, 555, "/withdraw 1234567812341234 100к/200")); code != 200 {
		t.Fatal(code)
	}
	var raw string
	if e := a.db.QueryRow("SELECT raw_update::text FROM telegram_updates WHERE update_id=3002").Scan(&raw); e != nil || strings.Contains(raw, "1234567812341234") || !fake.contains("Не отправляйте полный номер карты") {
		t.Fatal("full card number persisted or not rejected", e)
	}
	if !fake.called("deleteMessage") {
		t.Fatal("sensitive group message was not deleted")
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(3003, 555, "/withdraw 1234 5678 9012 3456 100к/200")); code != 200 {
		t.Fatal(code)
	}
	if e := a.db.QueryRow("SELECT raw_update::text FROM telegram_updates WHERE update_id=3003").Scan(&raw); e != nil || strings.Contains(raw, "5678 9012") || !strings.Contains(raw, "redacted") {
		t.Fatal("grouped card number persisted", e)
	}
}

func TestTelegramOnlyAllowsConfiguredGroup(t *testing.T) {
	a := testApp(t)
	_, _, _, card := fixtures(t, a)
	_, _, _, fake := telegramFixture(t, a, card)
	if code := telegramRequest(t, a, telegramMessageUpdateInChat(4001, 555, 555, "private", "/withdraw 1234 1/0")); code != 200 {
		t.Fatal(code)
	}
	if code := telegramRequest(t, a, telegramMessageUpdateInChat(4002, 555, -100999, "supergroup", "/withdraw 1234 1/0")); code != 200 {
		t.Fatal(code)
	}
	var count int
	if e := a.db.QueryRow("SELECT count(*) FROM drafts WHERE idempotency_key IN ('telegram:4001','telegram:4002')").Scan(&count); e != nil || count != 0 {
		t.Fatal("command outside configured group created a draft", count, e)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM telegram_updates WHERE update_id IN (4001,4002)").Scan(&count); e != nil || count != 0 {
		t.Fatal("command outside configured group was persisted", count, e)
	}
	if code := telegramRequest(t, a, telegramMessageUpdateInChat(4003, 555, -100999, "supergroup", "/start@metallist_test_bot")); code != 200 || !fake.contains("Telegram chat ID: -100999") {
		t.Fatal("group bootstrap did not disclose its chat ID", code)
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(4004, 555, "обычное сообщение в рабочей группе")); code != 200 {
		t.Fatal(code)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM telegram_updates WHERE update_id=4004").Scan(&count); e != nil || count != 0 {
		t.Fatal("ordinary group conversation was persisted", count, e)
	}
}

func TestTelegramCancelStopsPendingInputWithoutDraftOrPosting(t *testing.T) {
	a := testApp(t)
	_, _, _, card := fixtures(t, a)
	_, collector, _, fake := telegramFixture(t, a, card)
	if code := telegramRequest(t, a, telegramMessageUpdate(5001, 555, "/expense")); code != 200 {
		t.Fatal(code)
	}
	var count int
	if e := a.db.QueryRow("SELECT count(*) FROM telegram_dialogs WHERE user_id=$1 AND command='expense'", collector.ID).Scan(&count); e != nil || count != 1 {
		t.Fatal("expense input was not started", count, e)
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(5002, 555, "/cancel@metallist_test_bot")); code != 200 {
		t.Fatal(code)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM telegram_dialogs WHERE user_id=$1", collector.ID).Scan(&count); e != nil || count != 0 {
		t.Fatal("cancel left pending input", count, e)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM drafts WHERE created_by=$1", collector.ID).Scan(&count); e != nil || count != 0 {
		t.Fatal("cancel created a draft", count, e)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM postings").Scan(&count); e != nil || count != 0 {
		t.Fatal("cancel created postings", count, e)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM audit_events WHERE actor_id=$1 AND action='input_cancel' AND outcome='success'", collector.ID).Scan(&count); e != nil || count != 1 {
		t.Fatal("cancel audit missing", count, e)
	}
	if !fake.contains("Ввод отменён. Обычные сообщения больше не обрабатываются.") {
		t.Fatal("cancel acknowledgement missing")
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(5003, 555, "обычное сообщение после отмены")); code != 200 {
		t.Fatal(code)
	}
	if e := a.db.QueryRow("SELECT count(*) FROM telegram_updates WHERE update_id=5003").Scan(&count); e != nil || count != 0 {
		t.Fatal("ordinary message after cancel was processed", count, e)
	}
}

func TestTelegramBalanceCommandsUseLedgerAndRequestersCustodian(t *testing.T) {
	a := testApp(t)
	chief, _, bank, card := fixtures(t, a)
	_, collector, custodian, fake := telegramFixture(t, a, card)
	secondCard := id()
	if _, e := a.db.Exec("INSERT INTO cards(id,bank_id,owner_label,mask,last4,status) VALUES($1,$2,'Другой владелец','000000******5678','5678','retired')", secondCard, bank); e != nil {
		t.Fatal(e)
	}
	tx, e := a.tx()
	if e != nil {
		t.Fatal(e)
	}
	_, e = put(tx, "test_funding", id(), "tg-balance-funding:"+id(), chief.ID, time.Now(), time.Now(), []Posting{
		{Account: "1100", Side: "debit", Amount: 123_456, Card: card},
		{Account: "1100", Side: "debit", Amount: 6_789, Card: secondCard},
		{Account: "3100", Side: "credit", Amount: 130_245},
	}, "")
	if e != nil || tx.Commit() != nil {
		t.Fatal("funding failed", e)
	}
	tx, e = a.tx()
	if e != nil {
		t.Fatal(e)
	}
	_, e = put(tx, "test_cash", id(), "tg-balance-cash:"+id(), chief.ID, time.Now(), time.Now(), []Posting{
		{Account: "1200", Side: "debit", Amount: 45_600, Custodian: custodian},
		{Account: "3100", Side: "credit", Amount: 45_600},
	}, "")
	if e != nil || tx.Commit() != nil {
		t.Fatal("cash funding failed", e)
	}
	if _, e = a.db.Exec("INSERT INTO observations(id,card_id,observed_cents,observed_at,reporter_id,source) VALUES($1,$2,111_111,now(),$3,'test')", id(), card, chief.ID); e != nil {
		t.Fatal(e)
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(5101, 555, "/cards_balance@metallist_test_bot")); code != 200 {
		t.Fatal(code)
	}
	if !fake.contains("💳 Фактические балансы карт") || !fake.contains("Фактический итог по 1 из 2 карт: 1 111,11 ₽") || !fake.contains("000000******1234 — 1 111,11 ₽") || !fake.contains("000000******5678 — фактический остаток не зафиксирован") {
		t.Fatal("card balance response is incomplete")
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(5102, 555, "/my_balance")); code != 200 {
		t.Fatal(code)
	}
	if !fake.contains("👤 Ваш баланс наличных\n\n456 ₽") {
		t.Fatal("own cash balance response is wrong")
	}
	var views int
	if e := a.db.QueryRow("SELECT count(*) FROM audit_events WHERE actor_id=$1 AND action IN ('cards_balance_view','own_cash_balance_view') AND outcome='success'", collector.ID).Scan(&views); e != nil || views != 2 {
		t.Fatal("balance views were not audited", views, e)
	}
}

func TestTelegramCardBalancesArePaginated(t *testing.T) {
	a := testApp(t)
	_, _, bank, _ := fixtures(t, a)
	_, collector, custodian, fake := telegramFixture(t, a, "")
	for n := 0; n < 20; n++ {
		last4 := fmt.Sprintf("%04d", n)
		if _, e := a.db.Exec("INSERT INTO cards(id,bank_id,owner_label,mask,last4) VALUES($1,$2,'Тест','000000******' || $3,$3)", id(), bank, last4); e != nil {
			t.Fatal(e)
		}
	}
	if code := telegramRequest(t, a, telegramMessageUpdate(5201, 555, "/cards_balance")); code != 200 {
		t.Fatal(code)
	}
	if !fake.contains("страница 1 из 2") {
		t.Fatal("first balance page was not sent")
	}
	message, remove := a.telegramCallback(telegramActor{User: collector, CustodianID: custodian}, telegramTestGroup, 500, "cards:1")
	if message != "Страница балансов открыта" || remove || !fake.contains("страница 2 из 2") || !fake.called("editMessageText") {
		t.Fatal("second balance page was not sent", message, remove)
	}
}

func TestTelegramRegistersWebhookAndGroupMenu(t *testing.T) {
	a := testApp(t)
	_, _, _, card := fixtures(t, a)
	_, _, _, fake := telegramFixture(t, a, card)
	t.Setenv("TELEGRAM_WEBHOOK_URL", "https://example.test/telegram/webhook")
	a.telegramSetupCommands()
	if !fake.called("setWebhook") {
		t.Fatal("webhook was not registered")
	}
	call := fake.call("setMyCommands")
	if call == nil || !fake.hasCommandScope("chat") || !fake.hasCommandScope("all_group_chats") {
		t.Fatal("group command menus have wrong scopes", call)
	}
	commands, ok := call["commands"].([]interface{})
	if !ok || len(commands) != 12 {
		t.Fatal("group command menu has wrong size", call)
	}
	names := make([]string, 0, len(commands))
	for _, raw := range commands {
		command, ok := raw.(map[string]interface{})
		if !ok {
			t.Fatal("group command menu is malformed", call)
		}
		names = append(names, str(M(command), "command"))
	}
	if strings.Join(names, ",") != "start,topups,cards_balance,my_balance,expense,cashexpense,withdraw,transfer,handover,card_status,block_card,cancel" {
		t.Fatal("group command menu contains unexpected commands", names)
	}
}

func TestCollectorWebAccessIsRestricted(t *testing.T) {
	a := testApp(t)
	_, _, _, card := fixtures(t, a)
	_, collector, _, _ := telegramFixture(t, a, card)
	for _, check := range []struct {
		name string
		fn   handler
		url  string
	}{
		{"report", a.report, "/api/report"},
		{"registries", a.registries, "/api/registries"},
		{"registry rows", a.registryRows, "/api/registry/rows"},
		{"drafts", a.drafts, "/api/drafts"},
	} {
		w := httptest.NewRecorder()
		check.fn(w, httptest.NewRequest(http.MethodGet, check.url, nil), collector)
		if w.Code != 403 {
			t.Fatal("collector accessed", check.name, w.Code)
		}
	}
	if status, _ := req(t, a.draft, collector, M{"kind": "expense", "category": "salary", "amount": "1.00"}); status != 403 {
		t.Fatal("collector created web expense", status)
	}
	w := httptest.NewRecorder()
	a.catalog(w, httptest.NewRequest(http.MethodGet, "/api/catalog", nil), collector)
	var catalog M
	if e := json.Unmarshal(w.Body.Bytes(), &catalog); e != nil || w.Code != 200 || catalog["users"] != nil || catalog["merchants"] != nil || len(catalog["cards"].([]interface{})) != 1 {
		t.Fatal("collector catalog leaked unrelated data", w.Code, e)
	}
}

func TestTelegramWithdrawalBankFee(t *testing.T) {
	a := testApp(t)
	chief, _, _, card := fixtures(t, a)
	_, _, custodian, fake := telegramFixture(t, a, card)
	if _, err := a.db.Exec("UPDATE cards SET last4='3338',mask='000000******3338' WHERE id=$1", card); err != nil {
		t.Fatal(err)
	}
	message := "3338 100к/143500 комса 2400"
	telegramRequest(t, a, telegramMessageUpdate(9000, 555, "/withdraw"))
	telegramRequest(t, a, telegramMessageUpdate(9001, 555, message))
	telegramRequest(t, a, telegramMessageUpdate(9001, 555, message))
	var draftID string
	if err := a.db.QueryRow("SELECT id FROM drafts WHERE idempotency_key='telegram:9001'").Scan(&draftID); err != nil {
		t.Fatal(err)
	}
	if !fake.contains("Банк. Комиссия с этой карты: 2 400 ₽") || !fake.contains("Остаток: 143 500 ₽") {
		t.Fatal("fee preview missing")
	}
	var count int
	if err := a.db.QueryRow("SELECT count(*) FROM journal_entries").Scan(&count); err != nil || count != 0 {
		t.Fatal("preview posted money", count, err)
	}
	telegramRequest(t, a, telegramButtonUpdate(9002, 555, "confirm", draftID))
	telegramRequest(t, a, telegramButtonUpdate(9003, 555, "confirm", draftID))
	var expenseID, source, category, status string
	var fee int64
	if err := a.db.QueryRow("SELECT id,payload->>'source_id',payload->>'category',status,confirmed_amount_cents FROM drafts WHERE kind='expense' AND payload->>'withdrawal_id'=$1", draftID).Scan(&expenseID, &source, &category, &status, &fee); err != nil || source != card || category != "bank_fee" || status != "posted" || fee != 240_000 {
		t.Fatal("separate expense incorrect", source, category, status, fee, err)
	}
	if err := a.db.QueryRow("SELECT count(*) FROM journal_entries").Scan(&count); err != nil || count != 2 {
		t.Fatal("duplicate or missing events", count, err)
	}
	var cash, cardBalance, expense int64
	if err := a.db.QueryRow("SELECT COALESCE(SUM(CASE WHEN account='1200' AND custodian_id=$1 THEN CASE WHEN side='debit' THEN amount_cents ELSE -amount_cents END ELSE 0 END),0),COALESCE(SUM(CASE WHEN account='1100' AND card_id=$2 THEN CASE WHEN side='debit' THEN amount_cents ELSE -amount_cents END ELSE 0 END),0),COALESCE(SUM(CASE WHEN account='5300' AND category='bank_fee' THEN CASE WHEN side='debit' THEN amount_cents ELSE -amount_cents END ELSE 0 END),0) FROM postings", custodian, card).Scan(&cash, &cardBalance, &expense); err != nil || cash != 10_000_000 || cardBalance != -10_240_000 || expense != 240_000 {
		t.Fatal("wrong balances", cash, cardBalance, expense, err)
	}
	var observed int64
	if err := a.db.QueryRow("SELECT observed_cents FROM observations WHERE source=$1", "telegram:"+draftID).Scan(&observed); err != nil || observed != 14_350_000 {
		t.Fatal("observation changed", observed, err)
	}
	if err := a.db.QueryRow("SELECT count(*) FROM (SELECT entry_id FROM postings GROUP BY entry_id HAVING SUM(CASE WHEN side='debit' THEN amount_cents ELSE -amount_cents END)<>0) x").Scan(&count); err != nil || count != 0 {
		t.Fatal("unbalanced entries", count, err)
	}
	w := httptest.NewRecorder()
	a.report(w, httptest.NewRequest(http.MethodGet, "/api/report", nil), chief)
	var report M
	if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil || w.Code != 200 {
		t.Fatal("fee report failed", w.Code, err)
	}
	summary, ok := report["summary"].(map[string]interface{})
	if !ok || summary["expenses"] != "2400.00" || summary["profit"] != "-2400.00" || summary["merchant_payable"] != "0.00" || summary["balance_difference"] != "0.00" {
		t.Fatal("fee report disagrees with ledger", report)
	}
	if code, out := req(t, a.reverseDraft, chief, M{"id": draftID, "reason": "Test withdrawal correction"}); code != 200 {
		t.Fatal("withdrawal reversal", code, out)
	}
	if err := a.db.QueryRow("SELECT status FROM drafts WHERE id=$1", expenseID).Scan(&status); err != nil || status != "posted" {
		t.Fatal("withdrawal reversal changed bank fee", status, err)
	}
	for i := 0; i < 2; i++ {
		if code, out := req(t, a.reverseDraft, chief, M{"id": expenseID, "reason": "Test fee correction"}); code != 200 {
			t.Fatal("expense reversal", code, out)
		}
	}
	if err := a.db.QueryRow("SELECT COALESCE(SUM(CASE WHEN side='debit' THEN amount_cents ELSE -amount_cents END),0) FROM postings WHERE account='1100' AND card_id=$1", card).Scan(&cardBalance); err != nil || cardBalance != 0 {
		t.Fatal("reversal did not restore card", cardBalance, err)
	}
}

func TestTelegramWithdrawalBankFeeBatchAndRollback(t *testing.T) {
	a := testApp(t)
	_, _, _, card := fixtures(t, a)
	_, _, _, _ = telegramFixture(t, a, card)
	message := "/withdraw 1234 1к/0 комса 25,50; 1234 2к/3к; 1234 3к/0 комса 1к"
	telegramRequest(t, a, telegramMessageUpdate(9101, 555, message))
	var draftID string
	if err := a.db.QueryRow("SELECT id FROM drafts WHERE idempotency_key='telegram:9101'").Scan(&draftID); err != nil {
		t.Fatal(err)
	}
	// A database failure after the withdrawal entry must roll back the entire command.
	if _, err := a.db.Exec("CREATE FUNCTION qa_fail_fee() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.kind='expense' THEN RAISE EXCEPTION 'synthetic fee failure'; END IF; RETURN NEW; END $$; CREATE TRIGGER qa_fail_fee BEFORE INSERT ON drafts FOR EACH ROW EXECUTE FUNCTION qa_fail_fee()"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = a.db.Exec("DROP TRIGGER IF EXISTS qa_fail_fee ON drafts; DROP FUNCTION IF EXISTS qa_fail_fee()")
	})
	telegramRequest(t, a, telegramButtonUpdate(9102, 555, "confirm", draftID))
	var count int
	if err := a.db.QueryRow("SELECT (SELECT count(*) FROM journal_entries)+(SELECT count(*) FROM observations)+(SELECT count(*) FROM drafts WHERE kind='expense')").Scan(&count); err != nil || count != 0 {
		t.Fatal("partial posting after fee failure", count, err)
	}
	if _, err := a.db.Exec("DROP TRIGGER qa_fail_fee ON drafts; DROP FUNCTION qa_fail_fee()"); err != nil {
		t.Fatal(err)
	}
	telegramRequest(t, a, telegramButtonUpdate(9103, 555, "confirm", draftID))
	telegramRequest(t, a, telegramButtonUpdate(9104, 555, "confirm", draftID))
	var total int64
	if err := a.db.QueryRow("SELECT count(*),SUM(confirmed_amount_cents) FROM drafts WHERE kind='expense' AND payload->>'withdrawal_id'=$1", draftID).Scan(&count, &total); err != nil || count != 2 || total != 102_550 {
		t.Fatal("mixed batch expenses wrong", count, total, err)
	}
}

func TestTelegramWithdrawalBankFeeValidationAndRejection(t *testing.T) {
	a := testApp(t)
	_, _, _, card := fixtures(t, a)
	_, _, _, _ = telegramFixture(t, a, card)
	actor := telegramActor{User: User{Role: "collector"}}
	for _, input := range []string{"1234 100к/0 комса", "1234 100к/0 комса 0", "1234 100к/0 комса -1", "1234 100к/0 комса abc", "1234 100к/0 прогрев 1", "1234 100к/0 комса 92233720368548к", "1234 92233720368547758,07/0 комса 1", "1234 1к/0 комса 1;1234 2к/0 комса -1"} {
		if _, err := a.telegramParseWithdrawals(actor, input); err == nil {
			t.Fatalf("accepted invalid fee %q", input)
		}
	}
	telegramRequest(t, a, telegramMessageUpdate(9201, 555, "/withdraw 1234 100к/0 комса 2400"))
	var draftID string
	if err := a.db.QueryRow("SELECT id FROM drafts WHERE idempotency_key='telegram:9201'").Scan(&draftID); err != nil {
		t.Fatal(err)
	}
	telegramRequest(t, a, telegramButtonUpdate(9202, 555, "reject", draftID))
	telegramRequest(t, a, telegramButtonUpdate(9203, 555, "confirm", draftID))
	var count int
	if err := a.db.QueryRow("SELECT (SELECT count(*) FROM journal_entries)+(SELECT count(*) FROM observations)+(SELECT count(*) FROM drafts WHERE kind='expense')").Scan(&count); err != nil || count != 0 {
		t.Fatal("rejected fee changed money", count, err)
	}
}
