package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func topupsRegistry(t *testing.T, a *App, u User, merchant, day, status string, rows map[string]int64) string {
	t.Helper()
	var total int64
	for _, cents := range rows {
		total += cents
	}
	source, registry := id(), id()
	if _, err := a.db.Exec("INSERT INTO source_documents(id,kind,filename,sha256,media_type,byte_size,storage_path,uploader_id) VALUES($1,'test','synthetic',$2,'text/plain',1,'synthetic',$3)", source, strings.ReplaceAll(source, "-", "")+strings.ReplaceAll(registry, "-", ""), u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec("INSERT INTO registries(id,merchant_id,source_id,external_ref,status,total_cents,commission_cents,rate_bp,payment_date,confirmed_at) VALUES($1,$2,$3,$4,$5,$6,$7,400,$8,now())", registry, merchant, source, registry, status, total, fee(total, 400), day); err != nil {
		t.Fatal(err)
	}
	n := 0
	for card, cents := range rows {
		n++
		if _, err := a.db.Exec("INSERT INTO registry_rows(id,registry_id,row_no,raw,card_id,amount_cents) VALUES($1,$2,$3,'{}',$4,$5)", id(), registry, n, card, cents); err != nil {
			t.Fatal(err)
		}
	}
	return registry
}

func (f *fakeTelegram) last(method string) M {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if str(f.calls[i], "method") == method {
			return f.calls[i]
		}
	}
	return nil
}

func topupsButtons(call M) string {
	out := []string{}
	markup, _ := call["reply_markup"].(map[string]interface{})
	rows, _ := markup["inline_keyboard"].([]interface{})
	for _, row := range rows {
		for _, raw := range row.([]interface{}) {
			button := M(raw.(map[string]interface{}))
			out = append(out, str(button, "text")+"="+str(button, "callback_data"))
		}
	}
	return strings.Join(out, "|")
}

func topupsButton(updateID, sender, chat int64, chatType, data string) M {
	return M{"update_id": updateID, "callback_query": M{"id": "cb", "data": data, "from": M{"id": sender}, "message": M{"message_id": int64(500), "chat": M{"id": chat, "type": chatType}}}}
}

func TestTelegramTopupsSummaryAndCardPages(t *testing.T) {
	a := testApp(t)
	chief, merchant, bank, card := fixtures(t, a)
	_, _, _, fake := telegramFixture(t, a, card)
	if _, err := a.db.Exec("UPDATE banks SET name='Россельхозбанк' WHERE id=$1", bank); err != nil {
		t.Fatal(err)
	}
	today, yesterday, before := a.telegramTopupsDay(0), a.telegramTopupsDay(1), a.telegramTopupsDay(2)
	rows := map[string]int64{card: 20_000_000}
	for n := 0; n < 15; n++ {
		extra := id()
		last4 := fmt.Sprintf("%04d", n)
		if _, err := a.db.Exec("INSERT INTO cards(id,bank_id,owner_label,mask,last4) VALUES($1,$2,'Тест','000000******'||$3,$3)", extra, bank, last4); err != nil {
			t.Fatal(err)
		}
		rows[extra] = int64(1_000_000 - n*100)
	}
	first := topupsRegistry(t, a, chief, merchant, today, "posted", rows)
	// The same card in another registry is one card with a summed amount.
	topupsRegistry(t, a, chief, merchant, today, "posted", map[string]int64{card: 4_900_550})
	// A later commission correction reduces the amount to pay out.
	if _, err := a.db.Exec("INSERT INTO tariff_adjustments(id,registry_id,old_commission_cents,new_commission_cents,rate_bp,reason) VALUES($1,$2,0,100000,500,'test')", id(), first); err != nil {
		t.Fatal(err)
	}
	topupsRegistry(t, a, chief, merchant, today, "preview", map[string]int64{card: 77_700})
	topupsRegistry(t, a, chief, merchant, today, "reversed", map[string]int64{card: 88_800})
	topupsRegistry(t, a, chief, merchant, yesterday, "posted", map[string]int64{card: 100_000})

	// Sender 999 is a group member without a platform user.
	if code := telegramRequest(t, a, telegramMessageUpdate(9101, 999, "/topups@synthetic_bot")); code != 200 {
		t.Fatal(code)
	}
	total := int64(20_000_000 + 15*1_000_000 - 100*105 + 4_900_550)
	net := total - fee(total-4_900_550, 400) - fee(4_900_550, 400) - 100_000
	sent := fake.last("sendMessage")
	want := "Пополнения\n" + telegramTopupsDate(today) + " - " + telegramTopupsMoney(total) + "\nКарт: 16\nК выдаче: " + telegramTopupsMoney(net)
	if str(sent, "text") != want {
		t.Fatalf("summary: %q, want %q", str(sent, "text"), want)
	}
	if got := topupsButtons(sent); got != "Карты и суммы=topups:cards:"+today+":0|Вчера=topups:ago:1|Позавчера=topups:ago:2" {
		t.Fatal(got)
	}

	press := func(updateID int64, data string) M {
		t.Helper()
		if code := telegramRequest(t, a, topupsButton(updateID, 999, telegramTestGroup, "supergroup", data)); code != 200 {
			t.Fatal(code)
		}
		return fake.last("editMessageText")
	}
	page := press(9102, "topups:cards:"+today+":0")
	lines := strings.Split(str(page, "text"), "\n")
	if len(lines) != 17 || !strings.HasSuffix(lines[0], "страница 1 из 2") || lines[2] != "РСХБ 1234 - 249005,50" || lines[3] != "РСХБ 0000 - 10000" {
		t.Fatal(lines)
	}
	if got := topupsButtons(page); got != "Далее →=topups:cards:"+today+":1|К сводке=topups:day:"+today {
		t.Fatal(got)
	}
	// A page beyond the end shows the last one.
	for i, data := range []string{"topups:cards:" + today + ":1", "topups:cards:" + today + ":99"} {
		page = press(int64(9103+i), data)
		if lines = strings.Split(str(page, "text"), "\n"); len(lines) != 3 || lines[2] != "РСХБ 0014 - 9986" {
			t.Fatal(lines)
		}
	}
	page = press(9105, "topups:ago:1")
	if str(page, "text") != "Пополнения\n"+telegramTopupsDate(yesterday)+" - 1 000\nКарт: 1\nК выдаче: 960" || !strings.Contains(topupsButtons(page), "Сегодня=topups:ago:0|Позавчера") {
		t.Fatal(page)
	}
	page = press(9106, "topups:ago:2")
	if str(page, "text") != "Пополнения\n"+telegramTopupsDate(before)+" - 0\nКарт: 0\nК выдаче: 0" || strings.Contains(topupsButtons(page), "Карты") {
		t.Fatal(page)
	}
	edits := 0
	for _, call := range fake.calls {
		if str(call, "method") == "editMessageText" {
			edits++
		}
	}
	for i, data := range []string{"topups:", "topups:ago:3", "topups:day:2026-99-99", "topups:cards:" + today + ":-1", "topups:cards:" + today} {
		press(int64(9110+i), data)
		if str(fake.last("answerCallbackQuery"), "text") != "Неизвестная кнопка" {
			t.Fatal("malformed button accepted", data)
		}
	}
	after := 0
	for _, call := range fake.calls {
		if str(call, "method") == "editMessageText" {
			after++
		}
	}
	if after != edits {
		t.Fatal("malformed button edited the message")
	}
	var views, entries, drafts int
	if err := a.db.QueryRow("SELECT (SELECT count(*) FROM audit_events WHERE action='topups_view' AND actor_id IS NULL AND detail->>'telegram_id'='999'),(SELECT count(*) FROM journal_entries),(SELECT count(*) FROM drafts)").Scan(&views, &entries, &drafts); err != nil || views != 6 || entries != 0 || drafts != 0 {
		t.Fatal(views, entries, drafts, err)
	}
}

func TestTelegramTopupsAccess(t *testing.T) {
	a := testApp(t)
	_, _, _, card := fixtures(t, a)
	_, _, _, fake := telegramFixture(t, a, card)
	for i, viewer := range []int64{272595890, 8076286107} {
		if code := telegramRequest(t, a, telegramMessageUpdateInChat(int64(9201+i), viewer, viewer, "private", "/topups")); code != 200 {
			t.Fatal(code)
		}
		call := fake.last("sendMessage")
		if !strings.HasPrefix(str(call, "text"), "Пополнения\n") || fmt.Sprint(call["chat_id"]) != fmt.Sprint(float64(viewer)) {
			t.Fatal(call)
		}
		telegramRequest(t, a, topupsButton(int64(9211+i), viewer, viewer, "private", "topups:ago:1"))
		if !strings.Contains(str(fake.last("editMessageText"), "text"), telegramTopupsDate(a.telegramTopupsDay(1))) {
			t.Fatal("private button did not work")
		}
	}
	count := func() int {
		var n int
		if err := a.db.QueryRow("SELECT count(*) FROM audit_events WHERE action='topups_view'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := count()
	// Other private chats and other groups get nothing, including the linked collector 555.
	telegramRequest(t, a, telegramMessageUpdateInChat(9221, 999, 999, "private", "/topups"))
	telegramRequest(t, a, telegramMessageUpdateInChat(9222, 555, 555, "private", "/topups"))
	telegramRequest(t, a, topupsButton(9223, 999, 999, "private", "topups:ago:0"))
	telegramRequest(t, a, telegramMessageUpdateInChat(9224, 272595890, -100999, "supergroup", "/topups"))
	telegramRequest(t, a, topupsButton(9225, 272595890, -100999, "supergroup", "topups:ago:0"))
	if count() != before {
		t.Fatal("top-ups were shown outside the allowed chats")
	}
	// The viewer permission does not open other group commands.
	telegramRequest(t, a, telegramMessageUpdate(9226, 272595890, "/cards_balance"))
	if !strings.HasPrefix(str(fake.last("sendMessage"), "text"), "Доступ не настроен") {
		t.Fatal("viewer reached card balances")
	}
}

func TestTelegramTopupsKeepsAccountingMenu(t *testing.T) {
	a := testApp(t)
	_, _, _, card := fixtures(t, a)
	admin, _, _, fake := telegramFixture(t, a, card)
	if _, err := a.db.Exec("UPDATE users SET telegram_id=272595890 WHERE id=$1", admin.ID); err != nil {
		t.Fatal(err)
	}
	menu := func(chat int64) string {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		names := ""
		for _, call := range fake.calls {
			scope, _ := call["scope"].(map[string]interface{})
			if str(call, "method") != "setMyCommands" || scope["chat_id"] != float64(chat) {
				continue
			}
			names = ""
			for _, raw := range call["commands"].([]interface{}) {
				names += str(M(raw.(map[string]interface{})), "command") + ","
			}
		}
		return names
	}
	a.telegramSetTopupsViewerCommands()
	if menu(272595890) != "start,balances,pending,topups," || menu(8076286107) != "topups,start,pending," {
		t.Fatal(menu(272595890), menu(8076286107))
	}
	telegramRequest(t, a, telegramMessageUpdateInChat(9301, 272595890, 272595890, "private", "/start"))
	if menu(272595890) != "start,balances,pending,topups," || !strings.Contains(str(fake.last("sendMessage"), "text"), "/topups") {
		t.Fatal("accounting start lost top-ups")
	}
	telegramRequest(t, a, telegramMessageUpdateInChat(9302, 272595890, 272595890, "private", "/topups"))
	if !strings.HasPrefix(str(fake.last("sendMessage"), "text"), "Пополнения\n") {
		t.Fatal("accounting adapter intercepted top-ups")
	}
	telegramRequest(t, a, topupsButton(9303, 272595890, 272595890, "private", "topups:ago:1"))
	if fake.last("editMessageText") == nil {
		t.Fatal("accounting adapter intercepted top-up button")
	}
}

func TestTelegramTopupsFormatting(t *testing.T) {
	for name, want := range map[string]string{"Россельхозбанк": "РСХБ", "АО «Россельхозбанк»": "РСХБ", "Сбербанк": "Сбер", "АЛЬФА-БАНК": "Альфа", "Т-Банк": "Т-Банк"} {
		if got := telegramBankShortName(name); got != want {
			t.Fatalf("%s: %s", name, got)
		}
	}
	if got := telegramTopupsMoney(250_095_400); got != "2 500 954" {
		t.Fatal(got)
	}
	loc := time.FixedZone("MSK", 3*60*60)
	if got := (&App{location: loc}).telegramTopupsDay(1); got != time.Now().In(loc).AddDate(0, 0, -1).Format("2006-01-02") {
		t.Fatal(got)
	}
}
