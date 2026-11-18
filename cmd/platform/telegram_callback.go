package main

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

func (a *App) telegramCallback(u telegramActor, chat, messageID int64, data string) (message string, remove bool) {
	if page, ok := telegramCardsBalancePageNumber(data); ok {
		if err := a.telegramCardsBalancePage(u, chat, messageID, page, 0); err != nil {
			return err.Error(), false
		}
		return "Страница балансов открыта", false
	}
	action, draftID, ok := strings.Cut(data, ":")
	if !ok || (action != "confirm" && action != "reject") || len(draftID) != 36 {
		return "Неизвестная кнопка", false
	}
	tx, e := a.tx()
	if e != nil {
		return "Не удалось открыть операцию", false
	}
	defer tx.Rollback()
	var kind, status, creator string
	var raw []byte
	e = tx.QueryRow("SELECT kind,status,created_by,payload FROM drafts WHERE id=$1 FOR UPDATE", draftID).Scan(&kind, &status, &creator, &raw)
	if e != nil {
		return "Операция не найдена", false
	}
	p, e := decodeMap(raw)
	if e != nil || creator != u.ID || p["telegram_confirmation_required"] != true || (kind != "withdrawal" && kind != "expense" && kind != "transfer" && kind != "handover") {
		return "Нет доступа к этой операции", false
	}
	storedChat, e := telegramInt(p["telegram_chat_id"])
	if e != nil || storedChat != chat {
		return "Нет доступа к этой операции", false
	}
	if e = telegramBindCard(tx, draftID, chat, messageID); e != nil {
		return "Не удалось сохранить карточку", false
	}
	defer func() {
		if remove {
			tx.Rollback()
			if err := a.telegramSyncCard(draftID, chat); err != nil {
				message = errTelegramDelivery.Error()
			}
		}
	}()
	if kind == "transfer" {
		return a.telegramSenderTransfer(tx, u, draftID, status, p, action)
	}
	if status == "posted" || status == "rejected" || status == "reversed" {
		if e = tx.Commit(); e != nil {
			return "Не удалось открыть итог", false
		}
		return "Операция уже обработана", true
	}
	if status != "draft" {
		return "Операция недоступна", false
	}
	if p["telegram_preview_sent"] != true {
		return "Предпросмотр ещё не доставлен. Повторите команду после получения сообщения.", false
	}
	if kind == "handover" {
		return a.telegramConfirmHandover(tx, u, draftID, p, action, chat)
	}
	if action == "reject" {
		if _, e = tx.Exec("UPDATE drafts SET status='rejected',payload=jsonb_set(payload,'{telegram_sender_confirmed}','false'::jsonb) WHERE id=$1", draftID); e != nil {
			return "Не удалось отклонить", false
		}
		if e = txAudit(tx, u.ID, "telegram", "draft_reject", kind, draftID, "success", "", M{}); e != nil || tx.Commit() != nil {
			return "Не удалось отклонить", false
		}
		return "Отклонено", true
	}
	amountCents, e := telegramInt(p["amount_cents"])
	if e != nil || amountCents <= 0 {
		return "Сумма черновика некорректна", false
	}
	if e = a.telegramValidateConfirmation(tx, u, kind, p); e != nil {
		a.logAudit(u.ID, "telegram", "draft_confirm", kind, draftID, "rejected", e.Error(), M{})
		return e.Error(), false
	}
	var lines []Posting
	if kind == "transfer" {
		lines, e = a.eventLines(tx, kind, p, amountCents)
	} else if kind == "expense" {
		lines, e = a.telegramExpenseLines(tx, p, amountCents)
	} else {
		lines, e = a.telegramWithdrawalLines(tx, p, amountCents)
	}
	if e != nil {
		a.logAudit(u.ID, "telegram", "draft_confirm", kind, draftID, "rejected", e.Error(), M{})
		return "Не удалось провести: " + e.Error(), false
	}
	now := time.Now()
	if _, e = put(tx, kind, draftID, "draft:"+draftID, u.ID, now, now, lines, ""); e != nil {
		return "Не удалось провести операцию", false
	}
	if kind == "withdrawal" {
		items, _ := telegramWithdrawalItems(p)
		for i, item := range items {
			if e = a.telegramPostWithdrawalFee(tx, u, draftID, i, item, now); e != nil {
				return "Не удалось провести банковскую комиссию", false
			}
			observed, _ := telegramInt(item["observed_cents"])
			observedAt := now.Add(time.Duration(i) * time.Microsecond)
			if _, e = tx.Exec("INSERT INTO observations(id,card_id,observed_cents,observed_at,reporter_id,source) VALUES($1,$2,$3,$4,$5,$6)", id(), str(item, "card_id"), observed, observedAt, u.ID, "telegram:"+draftID); e != nil {
				return "Не удалось сохранить остаток", false
			}
		}
	}
	if err := telegramCaptureBalance(tx, kind, p, u.ID); err != nil {
		return "Не удалось сохранить баланс", false
	}
	p["telegram_sender_confirmed"] = true
	if _, e = tx.Exec("UPDATE drafts SET status='posted',payload=$1,confirmed_by=$2,confirmed_at=$3,confirmed_amount_cents=$4 WHERE id=$5", encode(p), u.ID, now, amountCents, draftID); e != nil {
		return "Не удалось завершить операцию", false
	}
	auditDetail := M{"confirmed_cents": amountCents}
	if kind == "expense" {
		items, _ := telegramExpenseItems(p)
		auditDetail["item_count"] = len(items)
	} else if kind == "withdrawal" {
		items, _ := telegramWithdrawalItems(p)
		auditDetail["item_count"] = len(items)
	}
	if e = txAudit(tx, u.ID, "telegram", "draft_confirm", kind, draftID, "success", "", auditDetail); e != nil {
		return "Не удалось записать аудит", false
	}
	if e = tx.Commit(); e != nil {
		return "Не удалось провести операцию", false
	}
	return "Подтверждено", true
}

func telegramCardsBalancePageNumber(data string) (int, bool) {
	raw, ok := strings.CutPrefix(data, "cards:")
	if !ok || raw == "" || len(raw) > 4 {
		return 0, false
	}
	page, err := strconv.Atoi(raw)
	return page, err == nil && page >= 0
}

func (a *App) telegramValidateConfirmation(tx *sql.Tx, u telegramActor, kind string, p M) error {
	var currentCustodian, role string
	e := tx.QueryRow("SELECT role,COALESCE(custodian_id::text,'') FROM users WHERE id=$1 AND active FOR SHARE", u.ID).Scan(&role, &currentCustodian)
	if e != nil || currentCustodian != u.CustodianID || (!telegramFieldRole(role) && role != "chief") {
		return errors.New("Связь Telegram с ответственным изменилась")
	}
	if kind == "transfer" {
		if role != "collector" || str(p, "from_custodian_id") != currentCustodian || str(p, "to_custodian_id") == currentCustodian {
			return errors.New("Отправитель перевода изменился")
		}
		var active bool
		if e = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM custodians c JOIN users u ON u.custodian_id=c.id AND u.active AND u.role='collector' WHERE c.id=$1 AND c.active AND c.kind='collector')", str(p, "to_custodian_id")).Scan(&active); e != nil || !active {
			return errors.New("Получатель перевода недоступен")
		}
		return nil
	}
	if kind == "withdrawal" {
		if str(p, "custodian_id") != currentCustodian {
			return errors.New("Получатель наличных изменился")
		}
		var kind string
		if e = tx.QueryRow("SELECT kind FROM custodians WHERE id=$1 AND active", currentCustodian).Scan(&kind); e != nil || (telegramFieldRole(role) && kind != role) || (role == "chief" && kind != "chief") {
			return errors.New("Ответственный за наличные недоступен")
		}
		items, itemsErr := telegramWithdrawalItems(p)
		if itemsErr != nil {
			return errors.New("Список снятий повреждён")
		}
		var total int64
		for _, item := range items {
			cardID := str(item, "card_id")
			if e = a.telegramValidateCard(tx, cardID); e != nil {
				return e
			}
			itemAmount, amountErr := telegramInt(item["amount_cents"])
			observed, observedErr := telegramInt(item["observed_cents"])
			if amountErr != nil || itemAmount <= 0 || observedErr != nil || observed < 0 || itemAmount > math.MaxInt64-total {
				return errors.New("Сумма снятия или остаток некорректны")
			}
			fee, feeErr := telegramWithdrawalFee(item)
			if feeErr != nil || fee > math.MaxInt64-itemAmount {
				return errors.New("Некорректная сумма банковской комиссии")
			}
			total += itemAmount
		}
		claimed, claimedErr := telegramInt(p["amount_cents"])
		if claimedErr != nil || total != claimed {
			return errors.New("Общая сумма снятий изменилась")
		}
		return nil
	}
	items, e := telegramExpenseItems(p)
	if e != nil {
		return errors.New("Список расходов повреждён")
	}
	if str(items[0], "source_kind") == "cash" {
		var custodianKind string
		if e = tx.QueryRow("SELECT kind FROM custodians WHERE id=$1 AND active", currentCustodian).Scan(&custodianKind); e != nil || custodianKind != role {
			return errors.New("Ответственный за наличные недоступен")
		}
		cashExpense := p["telegram_cash_expense"] == true
		if cashExpense && len(items) != 1 {
			return errors.New("Наличный расход должен содержать одну позицию")
		}
		var total int64
		for _, item := range items {
			validCategory := str(item, "category") == "salary" && strings.TrimSpace(str(item, "comment")) != ""
			if cashExpense {
				validCategory = telegramCashExpenseCategory(str(item, "category"))
			}
			if str(item, "source_kind") != "cash" || !validCategory || str(item, "source_id") != currentCustodian || str(item, "card_id") != "" {
				return errors.New("Источник или категория расхода изменились")
			}
			amount, err := telegramInt(item["amount_cents"])
			if err != nil || amount <= 0 || amount > math.MaxInt64-total {
				return errors.New("Сумма расхода изменилась")
			}
			total += amount
		}
		claimed, claimErr := telegramInt(p["amount_cents"])
		if claimErr != nil || total != claimed {
			return errors.New("Сумма расхода изменилась")
		}
		return nil
	}
	var total int64
	for _, item := range items {
		cardID := str(item, "card_id")
		if str(item, "source_kind") != "card" || str(item, "source_id") != cardID {
			return errors.New("Источник расхода изменился")
		}
		if e = a.telegramValidateCard(tx, cardID); e != nil {
			return e
		}
		category := str(item, "category")
		if _, e = expenseAccount(category); e != nil {
			return errors.New("Категория недоступна")
		}
		if telegramFieldRole(role) && category != "warmup" && category != "bank_fee" {
			return errors.New("Доступны только прогрев и банковская комиссия")
		}
		itemAmount, amountErr := telegramInt(item["amount_cents"])
		if amountErr != nil || itemAmount <= 0 || itemAmount > math.MaxInt64-total {
			return errors.New("Сумма расхода некорректна")
		}
		total += itemAmount
	}
	claimed, e := telegramInt(p["amount_cents"])
	if e != nil || total != claimed {
		return errors.New("Общая сумма расходов изменилась")
	}
	return nil
}

func (a *App) telegramValidateCard(tx *sql.Tx, cardID string) error {
	var status string
	if e := tx.QueryRow("SELECT status FROM cards WHERE id=$1", cardID).Scan(&status); e != nil || status != "active" {
		return errors.New("Карта недоступна")
	}
	return nil
}

func (a *App) telegramExpenseLines(tx *sql.Tx, p M, expectedTotal int64) ([]Posting, error) {
	items, e := telegramExpenseItems(p)
	if e != nil {
		return nil, e
	}
	lines := make([]Posting, 0, len(items)*2)
	var cashLines []Posting
	if str(items[0], "source_kind") == "cash" {
		// Confirmation has checked that all items use the same category and cash
		// source. Check available cash against the batch total before posting.
		cashLines, e = a.eventLines(tx, "expense", items[0], expectedTotal)
		if e != nil {
			return nil, e
		}
	}
	var total int64
	for _, item := range items {
		itemAmount, err := telegramInt(item["amount_cents"])
		if err != nil || itemAmount <= 0 || itemAmount > math.MaxInt64-total {
			return nil, errors.New("сумма расхода некорректна")
		}
		if cashLines != nil {
			for _, line := range cashLines {
				line.Amount = itemAmount
				lines = append(lines, line)
			}
		} else {
			itemLines, err := a.eventLinesWithCardOverdraft(tx, "expense", item, itemAmount, true)
			if err != nil {
				return nil, err
			}
			lines = append(lines, itemLines...)
		}
		total += itemAmount
	}
	if total != expectedTotal {
		return nil, errors.New("общая сумма расходов изменилась")
	}
	return lines, nil
}

func (a *App) telegramWithdrawalLines(tx *sql.Tx, p M, expectedTotal int64) ([]Posting, error) {
	items, e := telegramWithdrawalItems(p)
	if e != nil {
		return nil, e
	}
	lines := make([]Posting, 0, len(items)*2)
	var total int64
	for _, item := range items {
		itemAmount, err := telegramInt(item["amount_cents"])
		if err != nil || itemAmount <= 0 || itemAmount > math.MaxInt64-total {
			return nil, errors.New("сумма снятия некорректна")
		}
		itemPayload := M{"card_id": str(item, "card_id"), "custodian_id": str(p, "custodian_id")}
		itemLines, err := a.eventLinesWithCardOverdraft(tx, "withdrawal", itemPayload, itemAmount, true)
		if err != nil {
			return nil, err
		}
		total += itemAmount
		lines = append(lines, itemLines...)
	}
	if total != expectedTotal {
		return nil, errors.New("общая сумма снятий изменилась")
	}
	return lines, nil
}

func telegramExpenseCount(n int) string {
	if n%10 == 1 && n%100 != 11 {
		return fmt.Sprintf("%d расход", n)
	}
	if n%10 >= 2 && n%10 <= 4 && (n%100 < 12 || n%100 > 14) {
		return fmt.Sprintf("%d расхода", n)
	}
	return fmt.Sprintf("%d расходов", n)
}

func telegramWithdrawalCount(n int) string {
	if n%10 == 1 && n%100 != 11 {
		return fmt.Sprintf("%d снятие", n)
	}
	if n%10 >= 2 && n%10 <= 4 && (n%100 < 12 || n%100 > 14) {
		return fmt.Sprintf("%d снятия", n)
	}
	return fmt.Sprintf("%d снятий", n)
}

// Each fee is a separate expense. The parent row lock and shared transaction
// make withdrawal, fees, observations and audit atomic and retry-safe.
func (a *App) telegramPostWithdrawalFee(tx *sql.Tx, u telegramActor, withdrawalID string, index int, item M, now time.Time) error {
	fee, err := telegramWithdrawalFee(item)
	if err != nil || fee == 0 {
		return err
	}
	card := str(item, "card_id")
	payload := M{"amount": rub(fee), "amount_cents": fee, "category": "bank_fee", "source_kind": "card", "source_id": card, "card_id": card, "telegram_mask": str(item, "telegram_mask"), "withdrawal_id": withdrawalID, "withdrawal_item_index": index, "telegram_sender_confirmed": true}
	lines, err := a.eventLinesWithCardOverdraft(tx, "expense", payload, fee, true)
	if err != nil {
		return err
	}
	expenseID := id()
	key := fmt.Sprintf("telegram-withdrawal-fee:%s:%d", withdrawalID, index)
	if _, err = tx.Exec("INSERT INTO drafts(id,kind,payload,status,created_by,idempotency_key,confirmed_by,confirmed_at,confirmed_amount_cents) VALUES($1,'expense',$2,'posted',$3,$4,$3,$5,$6)", expenseID, encode(payload), u.ID, key, now, fee); err != nil {
		return err
	}
	if _, err = put(tx, "expense", expenseID, "draft:"+expenseID, u.ID, now, now, lines, ""); err != nil {
		return err
	}
	return txAudit(tx, u.ID, "telegram", "draft_confirm", "expense", expenseID, "success", "", M{"withdrawal_id": withdrawalID, "withdrawal_item_index": index, "confirmed_cents": fee})
}
