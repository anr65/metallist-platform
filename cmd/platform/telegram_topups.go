package main

import (
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
)

const telegramTopupsPageSize = 15

// The owner allowed these Telegram accounts to read daily top-ups in a private
// chat with the bot. They get no other command or financial permission.
var telegramTopupsPrivateViewers = []int64{272595890, 8076286107}

func telegramTopupsPrivateViewer(telegramID int64) bool {
	for _, allowed := range telegramTopupsPrivateViewers {
		if telegramID == allowed {
			return true
		}
	}
	return false
}

// telegramTopupsUpdate handles the read-only command and its buttons. The caller
// has already checked the chat: the working group or an allowed private viewer.
// It reports false when the update is meant for another handler.
func (a *App) telegramTopupsUpdate(x telegramUpdate, sender, chat int64) (bool, error) {
	if x.CallbackQuery != nil {
		if !strings.HasPrefix(x.CallbackQuery.Data, "topups:") {
			return false, nil
		}
		answer := ""
		if err := a.telegramTopupsCallback(sender, chat, x.CallbackQuery.Message.MessageID, x.CallbackQuery.Data); err != nil {
			answer = err.Error()
		}
		// An expired callback cannot be answered; retrying it would not help.
		_ = a.telegramAnswer(x.CallbackQuery.ID, answer)
		return true, nil
	}
	if x.Message == nil || !strings.HasPrefix(strings.TrimSpace(x.Message.Text), "/") || telegramMessageCommand(x.Message.Text) != "topups" {
		return false, nil
	}
	err := a.telegramTopupsSummary(sender, chat, 0, a.telegramTopupsDay(0))
	if err != nil && !errors.Is(err, errTelegramDelivery) {
		err = a.telegramReply(chat, err.Error(), nil)
	}
	return true, err
}

// Days are Moscow calendar dates of actual payments.
func (a *App) telegramTopupsDay(daysAgo int) string {
	return time.Now().In(a.location).AddDate(0, 0, -daysAgo).Format("2006-01-02")
}

// Callback formats: topups:ago:N, topups:day:YYYY-MM-DD, topups:cards:YYYY-MM-DD:PAGE.
func (a *App) telegramTopupsCallback(sender, chat, messageID int64, data string) error {
	unknown := errors.New("Неизвестная кнопка")
	parts := strings.Split(data, ":")
	if len(parts) < 3 {
		return unknown
	}
	if parts[1] == "ago" && len(parts) == 3 {
		// «Вчера» means yesterday when the button is pressed, even on an old message.
		days, err := strconv.Atoi(parts[2])
		if err != nil || days < 0 || days > 2 {
			return unknown
		}
		return a.telegramTopupsSummary(sender, chat, messageID, a.telegramTopupsDay(days))
	}
	day := parts[2]
	if parsed, err := time.Parse("2006-01-02", day); err != nil || parsed.Format("2006-01-02") != day {
		return unknown
	}
	if parts[1] == "day" && len(parts) == 3 {
		return a.telegramTopupsSummary(sender, chat, messageID, day)
	}
	if parts[1] == "cards" && len(parts) == 4 {
		page, err := strconv.Atoi(parts[3])
		if err != nil || page < 0 {
			return unknown
		}
		return a.telegramTopupsCards(sender, chat, messageID, day, page)
	}
	return unknown
}

// Only posted registries count. Net is the merchant debt after commission and
// its later corrections, the same amount the registry list shows. Old registries
// without a payment date use their Moscow confirmation date, as tariffs do.
const telegramTopupsRegistriesSQL = `WITH day_registries AS (
 SELECT r.id,r.total_cents,r.total_cents-COALESCE(r.commission_cents,0)
  -COALESCE((SELECT sum(t.new_commission_cents-t.old_commission_cents) FROM tariff_adjustments t WHERE t.registry_id=r.id),0) AS net_cents
 FROM registries r
 WHERE r.status='posted' AND COALESCE(r.payment_date,(r.confirmed_at AT TIME ZONE 'Europe/Moscow')::date)=$1::date
)`

func (a *App) telegramTopupsSummary(sender, chat, messageID int64, day string) error {
	var total, net int64
	var cards int
	err := a.db.QueryRow(telegramTopupsRegistriesSQL+`
 SELECT COALESCE(sum(total_cents),0)::bigint,COALESCE(sum(net_cents),0)::bigint,
 (SELECT count(DISTINCT rr.card_id) FROM registry_rows rr JOIN day_registries d ON d.id=rr.registry_id)
 FROM day_registries`, day).Scan(&total, &net, &cards)
	if err != nil {
		return errors.New("Не удалось получить пополнения")
	}
	text := fmt.Sprintf("Пополнения\n%s - %s\nКарт: %d\nК выдаче: %s", telegramTopupsDate(day), telegramTopupsMoney(total), cards, telegramTopupsMoney(net))
	keyboard := []interface{}{}
	if cards > 0 {
		keyboard = append(keyboard, []interface{}{M{"text": "Карты и суммы", "callback_data": "topups:cards:" + day + ":0"}})
	}
	days := []interface{}{}
	for ago, label := range []string{"Сегодня", "Вчера", "Позавчера"} {
		if a.telegramTopupsDay(ago) != day {
			days = append(days, M{"text": label, "callback_data": "topups:ago:" + strconv.Itoa(ago)})
		}
	}
	keyboard = append(keyboard, days)
	a.telegramTopupsAudit(sender, M{"view": "summary", "day": day})
	return a.telegramTopupsSend(chat, messageID, text, keyboard)
}

func (a *App) telegramTopupsCards(sender, chat, messageID int64, day string, page int) error {
	rows, err := a.db.Query(telegramTopupsRegistriesSQL+`
 SELECT b.name,c.last4,sum(rr.amount_cents)::bigint AS cents
 FROM registry_rows rr JOIN day_registries d ON d.id=rr.registry_id
 JOIN cards c ON c.id=rr.card_id JOIN banks b ON b.id=c.bank_id
 GROUP BY c.id,b.name,c.last4 ORDER BY cents DESC,c.last4,c.id`, day)
	if err != nil {
		return errors.New("Не удалось получить карты")
	}
	defer rows.Close()
	lines := []string{}
	for rows.Next() {
		var bank, last4 string
		var cents int64
		if err = rows.Scan(&bank, &last4, &cents); err != nil {
			return errors.New("Не удалось получить карты")
		}
		lines = append(lines, fmt.Sprintf("%s %s - %s", telegramBankShortName(bank), last4, strings.ReplaceAll(telegramTopupsMoney(cents), " ", "")))
	}
	if rows.Err() != nil {
		return errors.New("Не удалось получить карты")
	}
	pageCount := max(1, (len(lines)+telegramTopupsPageSize-1)/telegramTopupsPageSize)
	// A reversal may shorten the list after the button was sent.
	page = min(page, pageCount-1)
	title := "Карты и суммы за " + telegramTopupsDate(day)
	if pageCount > 1 {
		title += fmt.Sprintf(" · страница %d из %d", page+1, pageCount)
	}
	if len(lines) == 0 {
		lines = append(lines, "Пополнений нет")
	}
	first := page * telegramTopupsPageSize
	text := title + "\n\n" + strings.Join(lines[first:min(first+telegramTopupsPageSize, len(lines))], "\n")
	keyboard := []interface{}{}
	navigation := []interface{}{}
	if page > 0 {
		navigation = append(navigation, M{"text": "← Назад", "callback_data": fmt.Sprintf("topups:cards:%s:%d", day, page-1)})
	}
	if page+1 < pageCount {
		navigation = append(navigation, M{"text": "Далее →", "callback_data": fmt.Sprintf("topups:cards:%s:%d", day, page+1)})
	}
	if len(navigation) > 0 {
		keyboard = append(keyboard, navigation)
	}
	keyboard = append(keyboard, []interface{}{M{"text": "К сводке", "callback_data": "topups:day:" + day}})
	a.telegramTopupsAudit(sender, M{"view": "cards", "day": day, "page": page + 1, "page_count": pageCount})
	return a.telegramTopupsSend(chat, messageID, text, keyboard)
}

func (a *App) telegramTopupsSend(chat, messageID int64, text string, keyboard []interface{}) error {
	markup := M{"inline_keyboard": keyboard}
	if messageID > 0 {
		return a.telegramEditMessageText(chat, messageID, text, markup)
	}
	return a.telegramReply(chat, text, markup)
}

// A viewer may have no platform account, so the Telegram ID is always recorded.
func (a *App) telegramTopupsAudit(sender int64, detail M) {
	var actor string
	_ = a.db.QueryRow("SELECT id FROM users WHERE telegram_id=$1 AND active", sender).Scan(&actor)
	detail["telegram_id"] = sender
	a.logAudit(actor, "telegram", "topups_view", "registry", "", "success", "", detail)
}

// A chat menu replaces all_private_chats, so it repeats the viewer's other commands.
func (a *App) telegramSetTopupsViewerCommands() {
	for _, viewer := range telegramTopupsPrivateViewers {
		commands := []M{{"command": "topups", "description": "Пополнения за день"}, {"command": "start", "description": "Начать работу"}, {"command": "pending", "description": "Ожидающие переводы"}}
		var accounting bool
		if e := a.db.QueryRow("SELECT EXISTS(SELECT 1 FROM users WHERE active AND role='sysadmin' AND telegram_id=$1)", viewer).Scan(&accounting); e != nil {
			log.Printf("Telegram top-up viewer role: %v", e)
			continue
		}
		if accounting {
			commands = telegramAccountingCommands(viewer)
		}
		if e := a.telegramCall("setMyCommands", M{"scope": M{"type": "chat", "chat_id": viewer}, "commands": commands}); e != nil {
			// Telegram refuses this until the viewer opens the private chat; /topups still works.
			log.Printf("Telegram top-up viewer commands: %v", e)
		}
	}
}

func telegramTopupsDate(day string) string {
	return day[8:10] + "." + day[5:7]
}

func telegramTopupsMoney(cents int64) string {
	return strings.TrimSuffix(telegramMoney(cents), " ₽")
}

// telegramBankShortName shortens the names the owner asked for and keeps the
// directory name of every other bank.
func telegramBankShortName(name string) string {
	lower := strings.ToLower(name)
	for _, bank := range []struct{ part, short string }{{"россельхоз", "РСХБ"}, {"сбербанк", "Сбер"}, {"альфа", "Альфа"}} {
		if strings.Contains(lower, bank.part) {
			return bank.short
		}
	}
	return name
}
