package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
)

type telegramMessage struct {
	MessageID int64  `json:"message_id"`
	Text      string `json:"text"`
	Chat      struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	} `json:"chat"`
	From struct {
		ID int64 `json:"id"`
	} `json:"from"`
}

type telegramUpdate struct {
	UpdateID      int64            `json:"update_id"`
	Message       *telegramMessage `json:"message"`
	CallbackQuery *struct {
		ID      string           `json:"id"`
		Data    string           `json:"data"`
		Message *telegramMessage `json:"message"`
		From    struct {
			ID int64 `json:"id"`
		} `json:"from"`
	} `json:"callback_query"`
}

type telegramActor struct {
	User
	CustodianID string
}

func telegramFieldRole(role string) bool {
	return role == "collector" || role == "operator"
}

var errTelegramDelivery = errors.New("Telegram временно недоступен")

// Reject full card numbers both as one string and in groups separated by spaces or hyphens.
var telegramSensitiveNumber = regexp.MustCompile(`(^|[^0-9])(?:[0-9][ -]?){11,18}[0-9]([^0-9]|$)`)

// A withdrawal starts with a short card suffix followed by amount/balance.
// Keep that field boundary from looking like a space-grouped PAN. Scan the
// remaining text as usual, including full numbers in amounts or later fields.
var telegramWithdrawalNumberBoundary = regexp.MustCompile(`(?mi)(^|[\n;])([ \t]*(?:/withdraw(?:@[a-z0-9_]+)?[ \t]+)?(?:[0-9]{4}|[0-9]{6}))[ \t]+([0-9]+(?:[.,][0-9]+)?[кk]?/)`)

func telegramHasSensitiveNumber(text string) bool {
	text = telegramWithdrawalNumberBoundary.ReplaceAllString(text, "${1}${2}:${3}")
	return telegramSensitiveNumber.MatchString(text)
}

func telegramAllowedGroup() (int64, bool) {
	chatID, e := strconv.ParseInt(strings.TrimSpace(os.Getenv("TELEGRAM_ALLOWED_CHAT_ID")), 10, 64)
	return chatID, e == nil && chatID < 0
}

func telegramGroupAllowed(chatID int64, chatType string) bool {
	allowed, ok := telegramAllowedGroup()
	return ok && chatID == allowed && (chatType == "group" || chatType == "supergroup")
}

func telegramCommand(token string) string {
	command := strings.TrimPrefix(token, "/")
	command, _, _ = strings.Cut(command, "@")
	return strings.ToLower(command)
}

func telegramMessageCommand(text string) string {
	words := strings.Fields(strings.TrimSpace(text))
	if len(words) == 0 {
		return ""
	}
	return telegramCommand(words[0])
}

func (a *App) telegram(w http.ResponseWriter, r *http.Request) {
	if os.Getenv("TELEGRAM_WEBHOOK_SECRET") == "" || telegramToken() == "" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost || r.Header.Get("X-Telegram-Bot-Api-Secret-Token") != os.Getenv("TELEGRAM_WEBHOOK_SECRET") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<16))
	if e != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var x telegramUpdate
	if e = json.Unmarshal(raw, &x); e != nil || x.UpdateID <= 0 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var sender, chat int64
	var chatType string
	if x.Message != nil {
		sender, chat, chatType = x.Message.From.ID, x.Message.Chat.ID, x.Message.Chat.Type
	} else if x.CallbackQuery != nil && x.CallbackQuery.Message != nil {
		sender, chat, chatType = x.CallbackQuery.From.ID, x.CallbackQuery.Message.Chat.ID, x.CallbackQuery.Message.Chat.Type
	}
	if sender <= 0 || chat == 0 {
		w.WriteHeader(http.StatusOK)
		return
	}
	if chatType == "private" && chat == sender {
		a.telegramPrivateUpdate(w, x, sender, chat)
		return
	}
	if !telegramGroupAllowed(chat, chatType) {
		if x.CallbackQuery != nil {
			_ = a.telegramAnswer(x.CallbackQuery.ID, "Эта группа не подключена")
		} else if x.Message != nil && (telegramMessageCommand(x.Message.Text) == "start" || telegramMessageCommand(x.Message.Text) == "help") {
			if chatType == "group" || chatType == "supergroup" {
				_ = a.telegramReply(chat, fmt.Sprintf("Эта группа ещё не подключена. Её Telegram chat ID: %d", chat), nil)
			} else {
				_ = a.telegramReply(chat, "Бот работает только в подключённой рабочей группе.", nil)
			}
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	if x.Message != nil && !strings.HasPrefix(strings.TrimSpace(x.Message.Text), "/") && telegramMessageCommand(x.Message.Text) != "зп" && !telegramHasSensitiveNumber(x.Message.Text) {
		var waiting bool
		e = a.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM telegram_dialogs d JOIN users u ON u.id=d.user_id WHERE u.telegram_id=$1 AND u.active AND d.expires_at>now())
 OR EXISTS(SELECT 1 FROM telegram_updates WHERE update_id=$2 AND raw_update->>'from_id'=$3 AND raw_update->>'chat_id'=$4)`, sender, x.UpdateID, fmt.Sprint(sender), fmt.Sprint(chat)).Scan(&waiting)
		if e != nil {
			http.Error(w, "database error", http.StatusInternalServerError)
			return
		}
		if !waiting {
			w.WriteHeader(http.StatusOK)
			return
		}
	}
	// Persist update identity for deduplication and audit, never arbitrary chat text.
	recorded := encode(M{"update_id": x.UpdateID, "from_id": sender, "chat_id": chat})
	if x.Message != nil {
		recorded = encode(M{"update_id": x.UpdateID, "from_id": sender, "chat_id": chat, "message_id": x.Message.MessageID, "type": "message", "redacted": telegramHasSensitiveNumber(x.Message.Text)})
	} else if x.CallbackQuery != nil {
		recorded = encode(M{"update_id": x.UpdateID, "from_id": sender, "chat_id": chat, "type": "callback_query"})
	}
	res, e := a.db.Exec("INSERT INTO telegram_updates(update_id,raw_update) VALUES($1,$2) ON CONFLICT DO NOTHING", x.UpdateID, recorded)
	if e != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	inserted, _ := res.RowsAffected()
	if x.Message != nil && telegramHasSensitiveNumber(x.Message.Text) {
		a.telegramDeleteMessage(chat, x.Message.MessageID)
		_ = a.telegramReply(chat, "Не отправляйте полный номер карты или другие секреты. В команде нужны только последние 4 или 6 цифр.", nil)
		w.WriteHeader(http.StatusOK)
		return
	}
	// Any member of the working group may read daily top-ups, even without a linked user.
	if handled, err := a.telegramTopupsUpdate(x, sender, chat); handled {
		if err != nil {
			http.Error(w, "telegram delivery failed", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	var u telegramActor
	e = a.db.QueryRow("SELECT id,login,name,role,COALESCE(custodian_id::text,'') FROM users WHERE telegram_id=$1 AND active", sender).Scan(&u.ID, &u.Login, &u.Name, &u.Role, &u.CustodianID)
	if e != nil || (!telegramFieldRole(u.Role) && u.Role != "chief") || u.CustodianID == "" {
		a.logAudit(u.ID, "telegram", "access_denied", "command", "", "rejected", "telegram_link_or_role", M{"update_id": x.UpdateID})
		_ = a.telegramReply(chat, "Доступ не настроен. Попросите системного администратора связать ваш Telegram ID и ответственного за наличные.", nil)
		w.WriteHeader(http.StatusOK)
		return
	}
	if x.CallbackQuery != nil {
		var message string
		var remove bool
		if strings.HasPrefix(x.CallbackQuery.Data, "ce:") {
			message, remove = a.telegramCashExpenseSelection(u, chat, x.CallbackQuery.Message.MessageID, x.CallbackQuery.Data)
			if message == errTelegramDelivery.Error() {
				http.Error(w, "telegram delivery failed", 500)
				return
			}
		} else if strings.HasPrefix(x.CallbackQuery.Data, "tr:") || strings.HasPrefix(x.CallbackQuery.Data, "ta:") {
			message, remove = a.telegramTransferInputCallback(u, chat, x.CallbackQuery.Message.MessageID, x.UpdateID, x.CallbackQuery.Data)
			if message == errTelegramDelivery.Error() {
				http.Error(w, "telegram delivery failed", http.StatusInternalServerError)
				return
			}
		} else {
			message, _ = a.telegramCallback(u, chat, x.CallbackQuery.Message.MessageID, x.CallbackQuery.Data)
			if message == errTelegramDelivery.Error() {
				http.Error(w, "telegram delivery failed", 500)
				return
			}
		}
		if e := a.telegramAnswer(x.CallbackQuery.ID, message); e != nil {
			http.Error(w, "telegram delivery failed", http.StatusInternalServerError)
			return
		}
		if remove && !a.telegramMessageIsOperationCard(chat, x.CallbackQuery.Message.MessageID) {
			a.telegramRemoveButtons(chat, x.CallbackQuery.Message.MessageID)
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	if inserted == 0 {
		handled, retryErr := a.retryCardStatusReply(u, x.Message, x.UpdateID)
		if handled {
			if retryErr != nil {
				http.Error(w, "telegram delivery failed", http.StatusInternalServerError)
			} else {
				if a.telegramInputAccepted(u, x.Message, x.UpdateID) {
					operation := a.telegramAcceptedOperation(u, x.UpdateID)
					_ = a.telegramResolveInputErrors(u, chat, operation)
					_ = a.telegramCleanupInputErrors(10)
				}
				w.WriteHeader(http.StatusOK)
			}
			return
		}
		if handled, retryErr := a.telegramRetryInputPrompt(u, x.Message, x.UpdateID); handled {
			if retryErr != nil {
				http.Error(w, "telegram delivery failed", 500)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		if e = a.telegramRetryPreview(x.UpdateID, chat); e != nil {
			http.Error(w, "telegram delivery failed", http.StatusInternalServerError)
			return
		}
		if a.telegramInputAccepted(u, x.Message, x.UpdateID) {
			operation := a.telegramAcceptedOperation(u, x.UpdateID)
			_ = a.telegramResolveInputErrors(u, chat, operation)
			_ = a.telegramCleanupInputErrors(10)
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	operation := a.telegramInputOperation(u, x.Message)
	if e = a.telegramHandleMessage(u, x.Message, x.UpdateID); e != nil {
		if !errors.Is(e, errTelegramDelivery) {
			a.logAudit(u.ID, "telegram", "message", "command", "", "rejected", e.Error(), M{"update_id": x.UpdateID})
		}
		if errors.Is(e, errTelegramDelivery) || a.telegramReportInputError(u, chat, x.UpdateID, operation, e) != nil {
			http.Error(w, "telegram delivery failed", http.StatusInternalServerError)
			return
		}
	} else if a.telegramInputAccepted(u, x.Message, x.UpdateID) {
		if e = a.telegramResolveInputErrors(u, chat, operation); e != nil {
			http.Error(w, "database error", 500)
			return
		}
		_ = a.telegramCleanupInputErrors(10)
	}
	w.WriteHeader(http.StatusOK)
}

func (a *App) telegramHandleMessage(u telegramActor, message *telegramMessage, updateID int64, expectedTransferToken ...string) error {
	text := strings.TrimSpace(message.Text)
	if text == "" {
		return nil
	}
	words := strings.Fields(text)
	command := telegramCommand(words[0])
	if command == "handover" && strings.HasPrefix(words[0], "/") {
		return a.telegramHandover(u, message, updateID, strings.TrimSpace(text[len(words[0]):]))
	}
	if command == "cashexpense" && strings.HasPrefix(words[0], "/") {
		return a.telegramCashExpenseStart(u, message.Chat.ID)
	}
	if command == "cancel" {
		cancelled, e := a.telegramCancelDialog(u.ID)
		if e != nil {
			return errors.New("Не удалось отменить ввод")
		}
		_ = a.telegramCleanupPrompts(10)
		a.logAudit(u.ID, "telegram", "input_cancel", "command", "", "success", "", M{"update_id": updateID, "active": cancelled})
		if !cancelled {
			return a.telegramReply(message.Chat.ID, "Активного ввода нет.", nil)
		}
		return a.telegramReply(message.Chat.ID, "Ввод отменён. Обычные сообщения больше не обрабатываются.", nil)
	}
	if command == "start" {
		salaryHelp := "\n\nЗарплаты можно отправить одним сообщением, по одной в строке:\nзп 50000 За октябрь\nзп 25000 За ноябрь"
		if telegramFieldRole(u.Role) {
			return a.telegramReply(message.Chat.ID, "Статусы: /card_status последние4 Активна|Лимит|Блок|Архив, /block_card последние4. Доступны /topups, /cards_balance, /my_balance, /withdraw, /expense и /cashexpense. Передача главному администратору: /handover 100000 — после вашего подтверждения вся сумма сразу поступит главному администратору. Сборщику также доступен /transfer для перевода наличных другому сборщику. Чтобы выйти из ввода, отправьте /cancel."+salaryHelp, nil)
		}
		return a.telegramReply(message.Chat.ID, "Статусы: /card_status последние4 Активна|Лимит|Блок|Архив, /block_card последние4. Доступны /topups, /cards_balance, /my_balance, /withdraw, /expense и /cashexpense. Для снятия: 0000 100к/200. Для расходов: по одной строке вида 0000 прогрев 230 или несколько строк сразу. Чтобы выйти из ввода, отправьте /cancel."+salaryHelp, nil)
	}
	if strings.HasPrefix(words[0], "/") && (command == "card_status" || command == "block_card") {
		return a.telegramCardStatusInput(u, message, updateID, command)
	}
	if command == "cards_balance" {
		return a.telegramCardsBalance(u, message.Chat.ID, updateID)
	}
	if command == "my_balance" {
		return a.telegramMyBalance(u, message.Chat.ID, updateID)
	}
	args := ""
	if command == "зп" {
		command = "salary"
		args = message.Text
	} else if strings.HasPrefix(words[0], "/") {
		if command != "withdraw" && command != "expense" && command != "transfer" {
			return errors.New("Доступны команды /start, /topups, /cards_balance, /my_balance, /expense, /cashexpense, /withdraw, /transfer, /handover и /cancel")
		}
		if len(words) > 1 {
			args = strings.TrimSpace(text[len(words[0]):])
		}
	} else {
		if _, err := a.cardStatusDialog(u, message.Chat.ID); err == nil {
			return a.telegramCardStatusInput(u, message, updateID, "")
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		e := a.db.QueryRow("SELECT command FROM telegram_dialogs WHERE user_id=$1 AND expires_at>now()", u.ID).Scan(&command)
		if e != nil {
			return errors.New("Сначала выберите команду /withdraw, /expense, /cashexpense или /transfer в меню")
		}
		args = text
	}
	if command == "cashexpense" {
		return a.telegramCashExpenseInput(u, message, updateID, args)
	}
	if command == "handover" {
		return a.telegramHandover(u, message, updateID, args)
	}
	if command == "transfer" && u.Role != "collector" {
		return errors.New("Перевод доступен только сборщику")
	}
	if args == "" {
		_, e := a.db.Exec("INSERT INTO telegram_dialogs(user_id,command,expires_at) VALUES($1,$2,now()+interval '10 minutes') ON CONFLICT(user_id) DO UPDATE SET command=EXCLUDED.command,expires_at=EXCLUDED.expires_at,updated_at=now(),context='{}'::jsonb", u.ID, command)
		if e != nil {
			return errors.New("Не удалось начать ввод")
		}
		if command == "transfer" {
			return a.telegramTransferOptions(u, message.Chat.ID)
		}
		if command == "withdraw" {
			return a.telegramSendInputPrompt(u, message.Chat.ID, command, "Введите снятия по одному в строке (последние 4 или 6 цифр карты).\nБез комиссии: 0000 100к/200\nС комиссией: 0000 100к/200 комса 2400\n/cancel — отмена", nil)
		}
		return a.telegramSendInputPrompt(u, message.Chat.ID, command, "Введите расходы по одному в строке (последние 4 или 6 цифр карты):\n0000 прогрев 230\n0000 комса 25,50\n/cancel — отмена", nil)
	}
	transferToken := ""
	payload := M{"telegram_prompt_message_id": a.telegramPromptMessage(u, message.Chat.ID, command), "telegram_confirmation_required": true, "telegram_sender_confirmed": false, "telegram_preview_sent": false, "telegram_chat_id": message.Chat.ID, "telegram_raw": text, "telegram_actor_name": u.Name}
	if command == "transfer" {
		var recipient telegramTransferRecipient
		fields := strings.Fields(args)
		amount := ""
		if !strings.HasPrefix(words[0], "/") {
			if len(fields) != 1 {
				return telegramFieldError("transfer", "amount", "invalid_amount", "Отправьте только сумму перевода, например: 1000,00 или 1к")
			}
			dialog, err := a.telegramTransferDialog(u)
			if err != nil || dialog.Recipient.ID == "" {
				return errors.New("Сначала выберите получателя кнопкой /transfer")
			}
			if len(expectedTransferToken) > 0 && expectedTransferToken[0] != dialog.Token {
				return errors.New("Ввод уже изменился. Повторите /transfer")
			}
			transferToken = dialog.Token
			recipient = dialog.Recipient
			amount = fields[0]
		} else {
			if len(fields) != 2 {
				return errors.New("Выберите получателя кнопкой /transfer и отправьте сумму")
			}
			choice, err := strconv.Atoi(fields[0])
			if err != nil || choice < 1 {
				return errors.New("Выберите номер получателя из списка /transfer")
			}
			recipients, err := a.telegramTransferRecipients(u)
			if err != nil || choice > len(recipients) {
				return errors.New("Получатель недоступен. Повторите /transfer")
			}
			recipient = recipients[choice-1]
			amount = fields[1]
		}
		name, err := a.telegramTransferRecipientActive(recipient.ID)
		if err != nil {
			return err
		}
		cents, err := telegramAmount(amount)
		if err != nil || cents <= 0 {
			return telegramFieldError("transfer", "amount", "invalid_amount", "Укажите положительную сумму перевода: 1000,00 или 1к")
		}
		var recipientUser string
		var recipientTelegram int64
		if err = a.db.QueryRow("SELECT id,COALESCE(telegram_id,0) FROM users WHERE custodian_id=$1 AND active AND role='collector'", recipient.ID).Scan(&recipientUser, &recipientTelegram); err != nil {
			return errors.New("Получатель недоступен")
		}
		payload["telegram_recipient_confirmation_required"] = true
		payload["telegram_sender_id"] = message.From.ID
		payload["telegram_recipient_user_id"] = recipientUser
		payload["telegram_recipient_id"] = recipientTelegram
		payload["amount"] = rub(cents)
		payload["amount_cents"] = cents
		payload["from_custodian_id"] = u.CustodianID
		payload["to_custodian_id"] = recipient.ID
		payload["to_custodian_name"] = name
	} else if command == "salary" {
		items, total, err := telegramParseSalaries(args, u.CustodianID)
		if err != nil {
			return err
		}
		heading, details := telegramCashExpensePreview(u.Name, items, total)
		if len(utf16.Encode([]rune(heading+"\n\n"+details))) > 4096 {
			return telegramFieldError("salary", "format", "preview_too_long", "Предпросмотр не помещается в сообщение. Сократите комментарии или разделите зарплаты на несколько сообщений")
		}
		payload["telegram_raw"] = message.Text
		payload["source_kind"] = "cash"
		payload["source_id"] = u.CustodianID
		payload["category"] = "salary"
		if len(items) == 1 {
			payload["comment"] = items[0]["comment"]
		}
		payload["amount"] = rub(total)
		payload["amount_cents"] = total
		payload["expense_items"] = items
	} else if command == "withdraw" {
		intents, e := a.telegramParseWithdrawals(u, args)
		if e != nil {
			return e
		}
		items := make([]M, 0, len(intents))
		var total int64
		for _, intent := range intents {
			if intent.Amount > math.MaxInt64-total {
				return errors.New("Общая сумма снятий слишком велика")
			}
			total += intent.Amount
			items = append(items, M{"card_id": intent.CardID, "amount_cents": intent.Amount, "observed_cents": intent.Observed, "telegram_mask": intent.Mask, "bank_fee_cents": intent.BankFee})
		}
		payload["amount"] = rub(total)
		payload["amount_cents"] = total
		payload["custodian_id"] = u.CustodianID
		payload["withdrawal_items"] = items
	} else if command == "expense" {
		intents, e := a.telegramParseExpenses(u, args)
		if e != nil {
			return e
		}
		items := make([]M, 0, len(intents))
		var total int64
		for _, intent := range intents {
			if intent.Amount > math.MaxInt64-total {
				return errors.New("Общая сумма расходов слишком велика")
			}
			total += intent.Amount
			items = append(items, M{"card_id": intent.CardID, "source_kind": "card", "source_id": intent.CardID, "category": intent.Category, "amount_cents": intent.Amount, "telegram_mask": intent.Mask})
		}
		payload["amount"] = rub(total)
		payload["amount_cents"] = total
		payload["expense_items"] = items
	}
	draftID := id()
	var e error
	if transferToken != "" {
		tx, err := a.tx()
		if err != nil {
			return errors.New("Не удалось сохранить перевод")
		}
		defer tx.Rollback()
		var claimed bool
		err = tx.QueryRow("DELETE FROM telegram_dialogs WHERE user_id=$1 AND command='transfer' AND expires_at>now() AND context->>'Token'=$2 AND context->'Recipient'->>'ID'=$3 RETURNING true", u.ID, transferToken, str(payload, "to_custodian_id")).Scan(&claimed)
		if err != nil || !claimed {
			return errors.New("Ввод уже завершён или изменился. Повторите /transfer")
		}
		_, e = tx.Exec("INSERT INTO drafts(id,kind,payload,created_by,idempotency_key) VALUES($1,$2,$3,$4,$5)", draftID, commandKind(command), encode(payload), u.ID, fmt.Sprintf("telegram:%d", updateID))
		if e == nil {
			e = tx.Commit()
		}
	} else {
		_, e = a.db.Exec("INSERT INTO drafts(id,kind,payload,created_by,idempotency_key) VALUES($1,$2,$3,$4,$5)", draftID, commandKind(command), encode(payload), u.ID, fmt.Sprintf("telegram:%d", updateID))
		if e == nil {
			_, _ = a.db.Exec("DELETE FROM telegram_dialogs WHERE user_id=$1", u.ID)
		}
	}
	if e != nil {
		return errors.New("Черновик не сохранён; повторите ввод")
	}

	auditDetail := M{"update_id": updateID}
	if commandKind(command) == "expense" {
		items, _ := telegramExpenseItems(payload)
		auditDetail["item_count"] = len(items)
	} else if command == "withdraw" {
		items, _ := telegramWithdrawalItems(payload)
		auditDetail["item_count"] = len(items)
	}
	a.logAudit(u.ID, "telegram", "draft_create", commandKind(command), draftID, "success", "", auditDetail)
	return a.telegramSendPreview(draftID, message.Chat.ID, payload)
}

func commandKind(command string) string {
	if command == "withdraw" {
		return "withdrawal"
	}
	if command == "transfer" {
		return "transfer"
	}
	return "expense"
}

func (a *App) telegramRetryPreview(updateID, chat int64) error {
	var draftID string
	var raw []byte
	var status string
	e := a.db.QueryRow("SELECT id,payload,status FROM drafts WHERE idempotency_key=$1", fmt.Sprintf("telegram:%d", updateID)).Scan(&draftID, &raw, &status)
	if e != nil || status != "draft" {
		return nil
	}
	p, e := decodeMap(raw)
	if e == nil && p["telegram_preview_sent"] != true {
		return a.telegramSendPreview(draftID, chat, p)
	}
	return nil
}

func (a *App) telegramSendPreview(draftID string, chat int64, p M) error {
	tx, err := a.tx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var raw []byte
	var status string
	if err = tx.QueryRow("SELECT payload,status FROM drafts WHERE id=$1 FOR UPDATE", draftID).Scan(&raw, &status); err != nil {
		return err
	}
	p, err = decodeMap(raw)
	if err != nil {
		return err
	}
	if status != "draft" || p["telegram_sender_confirmed"] == true {
		return nil
	}
	storedChat, _ := telegramInt(p["telegram_chat_id"])
	if storedChat != chat {
		return errors.New("Нет доступа к предпросмотру")
	}

	amountCents, _ := telegramInt(p["amount_cents"])
	actor := str(p, "telegram_actor_name")
	var heading, details string
	items, itemsErr := telegramExpenseItems(p)
	if p["telegram_handover"] == true {
		heading = "Подтвердите передачу главному администратору"
		details = "Отправитель: " + actor + "\nПолучатель: " + str(p, "to_custodian_name") + "\nСумма: " + telegramMoney(amountCents) + "\nПосле вашего подтверждения вся сумма сразу спишется с ваших наличных и поступит главному администратору. Дополнительное подтверждение не требуется."
	} else if str(p, "to_custodian_id") != "" {
		heading = "Подтвердите перевод наличных"
		details = "Отправитель: " + actor + "\nПолучатель: " + str(p, "to_custodian_name") + "\nСумма: " + telegramMoney(amountCents) + "\nПосле вашего подтверждения сумма будет зарезервирована до подтверждения получателем или главным администратором."
	} else if itemsErr == nil && str(items[0], "source_kind") == "cash" {
		heading, details = telegramCashExpensePreview(actor, items, amountCents)
	} else if itemsErr == nil && len(items) == 1 {
		itemAmount, _ := telegramInt(items[0]["amount_cents"])
		heading = "Подтвердите расход по карте"
		details = "Автор: " + actor + "\nКарта: " + str(items[0], "telegram_mask") + "\nСумма расхода: " + telegramMoney(itemAmount) + "\nКатегория: " + telegramCategoryName(str(items[0], "category"))
	} else if itemsErr == nil {
		heading = "Подтвердите расходы по картам"
		lines := []string{"Автор: " + actor}
		for i, item := range items {
			itemAmount, _ := telegramInt(item["amount_cents"])
			lines = append(lines, fmt.Sprintf("%d. %s · %s · %s", i+1, str(item, "telegram_mask"), telegramCategoryName(str(item, "category")), telegramMoney(itemAmount)))
		}
		lines = append(lines, "", "Итого: "+telegramMoney(amountCents))
		details = strings.Join(lines, "\n")
	} else {
		withdrawals, err := telegramWithdrawalItems(p)
		if err != nil {
			return err
		}
		if len(withdrawals) == 1 {
			itemAmount, _ := telegramInt(withdrawals[0]["amount_cents"])
			observed, _ := telegramInt(withdrawals[0]["observed_cents"])
			heading = "Подтвердите снятие и остаток по карте"
			details = "Автор: " + actor + "\nКарта: " + str(withdrawals[0], "telegram_mask") + "\nСумма снятия: " + telegramMoney(itemAmount) + "\nОстаток: " + telegramMoney(observed) + telegramWithdrawalFeePreview(withdrawals[0])
		} else {
			heading = "Подтвердите снятия и остатки по картам"
			lines := []string{"Автор: " + actor}
			for i, item := range withdrawals {
				itemAmount, _ := telegramInt(item["amount_cents"])
				observed, _ := telegramInt(item["observed_cents"])
				lines = append(lines, fmt.Sprintf("%d. %s · снято %s · остаток %s", i+1, str(item, "telegram_mask"), telegramMoney(itemAmount), telegramMoney(observed))+telegramWithdrawalFeePreview(item))
			}
			lines = append(lines, "", "Итого снято: "+telegramMoney(amountCents))
			details = strings.Join(lines, "\n")
		}
	}
	keyboard := M{"inline_keyboard": []interface{}{[]interface{}{M{"text": "Подтвердить", "callback_data": "confirm:" + draftID}, M{"text": "Отклонить", "callback_data": "reject:" + draftID}}}}
	if e := a.telegramPublishCard(tx, draftID, chat, heading+"\n\n"+details, keyboard); e != nil {
		return e
	}
	prompt, _ := telegramInt(p["telegram_prompt_message_id"])
	if err = queueTelegramPromptDeletion(tx, chat, prompt); err != nil {
		return err
	}
	_, e := tx.Exec("UPDATE drafts SET payload=jsonb_set(payload,'{telegram_preview_sent}','true'::jsonb) WHERE id=$1 AND status='draft'", draftID)
	if e != nil {
		return e
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	_ = a.telegramCleanupPrompts(10)
	return nil
}

func telegramCashExpensePreview(actor string, items []M, total int64) (string, string) {
	source := "Автор: " + actor + "\nИсточник: наличные автора"
	if len(items) == 1 {
		item := items[0]
		heading := "Подтвердите расход «" + telegramCategoryName(str(item, "category")) + "»"
		return heading, source + "\nСумма: " + telegramMoney(total) + "\nКомментарий: " + str(item, "comment")
	}
	lines := []string{source}
	for i, item := range items {
		amount, _ := telegramInt(item["amount_cents"])
		lines = append(lines, fmt.Sprintf("%d. %s · %s", i+1, telegramMoney(amount), str(item, "comment")))
	}
	return "Подтвердите зарплаты", strings.Join(append(lines, "", "Итого: "+telegramMoney(total)), "\n")
}

func telegramInt(v interface{}) (int64, error) {
	switch x := v.(type) {
	case int64:
		return x, nil
	case json.Number:
		return x.Int64()
	default:
		return 0, errors.New("неверная сумма")
	}
}

func telegramExpenseItems(p M) ([]M, error) {
	if raw, ok := p["expense_items"]; ok {
		var items []M
		switch list := raw.(type) {
		case []M:
			items = list
		case []interface{}:
			items = make([]M, 0, len(list))
			for _, value := range list {
				item, ok := value.(map[string]interface{})
				if !ok {
					return nil, errors.New("список расходов повреждён")
				}
				items = append(items, M(item))
			}
		default:
			return nil, errors.New("список расходов повреждён")
		}
		if len(items) == 0 || len(items) > telegramBatchLimit {
			return nil, errors.New("список расходов повреждён")
		}
		return items, nil
	}
	// Backward compatibility for drafts created before batch input was introduced.
	if str(p, "category") != "" {
		return []M{{"card_id": str(p, "card_id"), "source_kind": str(p, "source_kind"), "source_id": str(p, "source_id"), "category": str(p, "category"), "amount_cents": p["amount_cents"], "telegram_mask": str(p, "telegram_mask")}}, nil
	}
	return nil, errors.New("это не расход")
}

func telegramWithdrawalItems(p M) ([]M, error) {
	if raw, ok := p["withdrawal_items"]; ok {
		var items []M
		switch list := raw.(type) {
		case []M:
			items = list
		case []interface{}:
			items = make([]M, 0, len(list))
			for _, value := range list {
				item, ok := value.(map[string]interface{})
				if !ok {
					return nil, errors.New("список снятий повреждён")
				}
				items = append(items, M(item))
			}
		default:
			return nil, errors.New("список снятий повреждён")
		}
		if len(items) == 0 || len(items) > telegramBatchLimit {
			return nil, errors.New("список снятий повреждён")
		}
		return items, nil
	}
	// Backward compatibility for drafts created before batch input was introduced.
	if str(p, "card_id") != "" && p["observed_cents"] != nil {
		return []M{{"card_id": str(p, "card_id"), "amount_cents": p["amount_cents"], "observed_cents": p["observed_cents"], "telegram_mask": str(p, "telegram_mask")}}, nil
	}
	return nil, errors.New("это не снятие")
}

func (a *App) telegramReply(chat int64, message string, markup interface{}) error {
	body := M{"chat_id": chat, "text": message}
	if markup != nil {
		body["reply_markup"] = markup
	}
	if e := a.telegramCall("sendMessage", body); e != nil {
		return errTelegramDelivery
	}
	return nil
}

func (a *App) telegramAnswer(callbackID, message string) error {
	return a.telegramCall("answerCallbackQuery", M{"callback_query_id": callbackID, "text": message})
}

func (a *App) telegramRemoveButtons(chat, messageID int64) {
	_ = a.telegramCall("editMessageReplyMarkup", M{"chat_id": chat, "message_id": messageID, "reply_markup": M{"inline_keyboard": []interface{}{}}})
}

func (a *App) telegramDeleteMessage(chat, messageID int64) {
	_ = a.telegramCall("deleteMessage", M{"chat_id": chat, "message_id": messageID})
}

func telegramWithdrawalFee(item M) (int64, error) {
	if item["bank_fee_cents"] == nil {
		return 0, nil // Older drafts have no attached fee.
	}
	fee, err := telegramInt(item["bank_fee_cents"])
	if err != nil || fee < 0 {
		return 0, errors.New("Некорректная сумма банковской комиссии")
	}
	return fee, nil
}

func telegramWithdrawalFeePreview(item M) string {
	fee, _ := telegramWithdrawalFee(item)
	if fee == 0 {
		return ""
	}
	return "\nБанк. Комиссия с этой карты: " + telegramMoney(fee)
}
