package main

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
)

func optionalBool(m M, key string) (interface{}, error) {
	value, present := m[key]
	if !present || value == nil {
		return nil, nil
	}
	switch value {
	case true, "true":
		return true, nil
	case false, "false":
		return false, nil
	}
	return nil, errors.New("неверный признак «Живая»")
}

// setCardLive changes the «Живая» flag. It only affects card selection
// recommendations, never balances or history.
func setCardLive(tx *sql.Tx, actor, cardID string, m M) error {
	value, err := optionalBool(m, "live")
	if err != nil || value == nil {
		return err
	}
	var previous bool
	if err = tx.QueryRow("SELECT live FROM cards WHERE id=$1 FOR UPDATE", cardID).Scan(&previous); err != nil {
		return errors.New("карта не найдена")
	}
	if previous == value.(bool) {
		return nil
	}
	if _, err = tx.Exec("UPDATE cards SET live=$2 WHERE id=$1", cardID, value); err != nil {
		return err
	}
	return txAudit(tx, actor, "web", "card_live_change", "card", cardID, "success", "", M{"before": previous, "after": value})
}

// bankWithdrawalLimit sets or clears the bank's monthly per-card withdrawal
// limit used to warn before a card is given to a merchant.
func (a *App) bankWithdrawalLimit(w http.ResponseWriter, r *http.Request, u User) {
	if r.Method != http.MethodPost || !a.require(w, u, "chief", "operator") {
		return
	}
	m, err := jsonBody(r)
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	bankID := str(m, "bank_id")
	if !validID(bankID) {
		fail(w, http.StatusBadRequest, errors.New("выберите банк"))
		return
	}
	var limit interface{}
	raw := strings.TrimSpace(strings.NewReplacer(" ", "", "\u00a0", "").Replace(str(m, "limit")))
	if raw != "" {
		cents, parseErr := amount(raw)
		if parseErr != nil || cents <= 0 || cents > 100000000000 {
			fail(w, http.StatusBadRequest, errors.New("укажите лимит снятий в рублях больше нуля или оставьте поле пустым"))
			return
		}
		limit = cents
	}
	tx, err := a.tx()
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	defer tx.Rollback()
	var previous sql.NullInt64
	if err = tx.QueryRow("SELECT withdrawal_limit_cents FROM banks WHERE id=$1 FOR UPDATE", bankID).Scan(&previous); err != nil {
		fail(w, http.StatusBadRequest, errors.New("банк не найден"))
		return
	}
	if _, err = tx.Exec("UPDATE banks SET withdrawal_limit_cents=$2 WHERE id=$1", bankID, limit); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	var before interface{}
	if previous.Valid {
		before = previous.Int64
	}
	if err = txAudit(tx, u.ID, "web", "bank_withdrawal_limit_change", "bank", bankID, "success", "", M{"before_cents": before, "after_cents": limit}); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	if err = tx.Commit(); err != nil {
		fail(w, http.StatusConflict, err)
		return
	}
	respond(w, 200, M{"id": bankID})
}
