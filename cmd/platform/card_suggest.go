package main

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"time"
)

// Pilot values from the 24.11.2026 block analysis and the owner's 30.11.2026
// rules. They only rank and skip cards in a recommendation; they are not
// approved hard limits (docs/to-be/cards-and-limits.md, docs/open-questions.md).
const (
	suggestWeeklyCap       = 2         // payments (posted + open requests) per balance group in 7 days
	suggestStaleDays       = 10        // without use for longer the card is considered withdrawn
	suggestExpectedPayment = 250000_00 // cents; a typical single merchant payment
	suggestBankPrior       = 10.0      // pseudo-cards pulling a bank's block rate to the global rate
	suggestRecentWeight    = 0.693     // ln 2: each recent payment roughly doubles the risk
	suggestTurnoverWeight  = 0.693     // ln 2 per 1 000 000 ₽ of lifetime turnover
	suggestAgeWeight       = 0.405     // ln 1.5 per week since the card was added: prefer fresh cards
	suggestSameBankWeight  = 0.405     // ln 1.5: spread one request across banks
	suggestHighBankRatio   = 1.5       // smoothed bank block rate at least 1.5x the global rate
	suggestHighTurnover    = 2000000   // ₽, the range with the highest observed block rate
)

type cardFacts struct {
	ID, Mask, Bank, BankID, Group, Status, FullName, Phone string
	MonthEnd                                               bool
	Live, PanSaved                                         bool
	Recent, GroupUses                                      int
	TurnoverCents, WithdrawnMonthCents, Balance            int64
	ReservedCents                                          int64 // expected payments of open requests from the last 7 days
	LimitCents                                             sql.NullInt64
	AddedAt, LastActivity                                  sql.NullTime
	bankN, bankBlocked                                     float64
	bankRatio, base                                        float64
}

// Headroom is how much more can still be withdrawn from the card this month
// after its current balance; NULL limit means the bank limit is not set.
// Balance is the last reported one plus later movements (cardFactsQuery).
func (c cardFacts) limitHeadroom() (int64, bool) {
	if !c.LimitCents.Valid {
		return 0, false
	}
	balance := c.Balance
	if balance < 0 {
		balance = 0
	}
	return c.LimitCents.Int64 - c.WithdrawnMonthCents - balance, true
}

// freeHeadroom is the headroom left once open requests are paid. Decisions use
// it; the form shows the headroom and the reserved part separately.
func (c cardFacts) freeHeadroom() (int64, bool) {
	headroom, ok := c.limitHeadroom()
	return headroom - c.ReservedCents, ok
}

func (c cardFacts) stale(now time.Time) bool {
	return !c.LastActivity.Valid || c.LastActivity.Time.Before(now.Add(-suggestStaleDays*24*time.Hour))
}

// blockers lists why a card must not be suggested; manual selection stays possible.
func (c cardFacts) blockers(now time.Time) []string {
	out := []string{}
	if c.stale(now) {
		out = append(out, "stale")
	}
	if c.Live && c.GroupUses > 0 {
		out = append(out, "live_used")
	}
	if headroom, ok := c.freeHeadroom(); ok && headroom < suggestExpectedPayment && !c.MonthEnd {
		out = append(out, "limit")
	}
	if c.Recent >= suggestWeeklyCap {
		out = append(out, "recent")
	}
	return out
}

func cardRiskLevel(c cardFacts) (string, []string) {
	reasons := []string{}
	score := 0
	if c.bankRatio >= suggestHighBankRatio {
		reasons = append(reasons, "банк с частыми блокировками")
		score += 2
	}
	if c.Recent > 0 {
		reasons = append(reasons, fmt.Sprintf("оплат за 7 дней: %d", c.Recent))
		score += c.Recent
	}
	if c.TurnoverCents >= suggestHighTurnover*100 {
		reasons = append(reasons, "большой накопленный оборот")
		score++
	}
	if headroom, ok := c.freeHeadroom(); ok && headroom < 2*suggestExpectedPayment && !c.MonthEnd {
		reasons = append(reasons, "лимита снятий хватит на одну оплату")
		score++
	}
	switch {
	case score >= 2:
		return "high", reasons
	case score == 1:
		return "medium", reasons
	}
	return "low", reasons
}

// lastMonthDay reports whether now is the last calendar day of the Moscow
// month. Owner rule 30.11.2026: a card given out that day is withdrawn on the
// 1st, when the bank's monthly withdrawal limit resets, so the limit does not
// stop it and cards in status «Лимит» can be given out too.
// appNow is the clock for card selection rules; tests replace it.
var appNow = time.Now

func lastMonthDay(now time.Time) bool {
	loc, _ := time.LoadLocation("Europe/Moscow")
	return now.In(loc).AddDate(0, 0, 1).Day() == 1
}

// requestableStatusSQL is the card status condition for new payment requests.
func requestableStatusSQL(alias string, now time.Time) string {
	if lastMonthDay(now) {
		return alias + "status IN ('active','limit')"
	}
	return alias + "status='active'"
}

func moscowMonthStart(now time.Time) time.Time {
	loc, _ := time.LoadLocation("Europe/Moscow")
	local := now.In(loc)
	return time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, loc)
}

// Usage is counted per balance group: a virtual card shares its plastic card's
// bank account, so the bank sees payments and withdrawals together.
// $1 = start of the 7-day window, $2 = start of the Moscow month, $3 = expected
// payment for an open request row without an amount.
//
// The ledger balance keeps withdrawals nobody recorded, so the group's last
// reported balance replaces it, plus movements made after the report. A reversal
// follows the entry it corrects: undoing an older entry moves no money. Registries
// are dated by midnight, so on the report's own day their posting time decides.
const cardFactsQuery = `WITH grp AS (
	SELECT id, COALESCE(physical_card_id, id) AS g FROM cards
), posted AS (
	SELECT grp.g, rr.amount_cents, COALESCE(r.payment_date::timestamptz, r.confirmed_at) AS paid_at
	FROM registry_rows rr JOIN registries r ON r.id=rr.registry_id JOIN grp ON grp.id=rr.card_id
	WHERE r.status='posted' AND rr.amount_cents IS NOT NULL
), pending AS (
	SELECT grp.g, count(*) FILTER (WHERE p.created_at >= $1) AS recent, count(*) AS n, max(p.created_at) AS last_at,
		COALESCE(sum(COALESCE(pr.planned_cents,$3::bigint)) FILTER (WHERE p.created_at >= $1),0)::bigint AS reserved
	FROM payment_request_rows pr JOIN payment_requests p ON p.id=pr.request_id JOIN grp ON grp.id=pr.card_id
	WHERE p.deleted_at IS NULL
	  AND NOT EXISTS (SELECT 1 FROM registries x WHERE x.payment_request_id=p.id AND x.status<>'deleted')
	GROUP BY grp.g
), usage AS (
	SELECT g, COALESCE(sum(amount_cents),0)::bigint AS turnover, count(*) AS n,
		count(*) FILTER (WHERE paid_at >= $1) AS recent, max(paid_at) AS last_paid, min(paid_at) AS first_paid
	FROM posted GROUP BY g
), added AS (
	SELECT grp.g, min(a.at) AS at FROM audit_events a JOIN grp ON grp.id=a.object_id
	WHERE a.object_type='card' AND a.action='catalog_create' GROUP BY grp.g
), reported AS (
	SELECT DISTINCT ON (grp.g) grp.g, o.observed_cents, o.observed_at
	FROM observations o JOIN grp ON grp.id=o.card_id
	ORDER BY grp.g, o.observed_at DESC, o.created_at DESC, o.id DESC
), money AS (
	SELECT grp.g,
		(COALESCE(rep.observed_cents,0) + COALESCE(sum(CASE WHEN p.side='debit' THEN p.amount_cents ELSE -p.amount_cents END) FILTER (WHERE
			rep.g IS NULL OR COALESCE(o.occurred_at,j.occurred_at) > rep.observed_at
			OR (COALESCE(o.event_type,j.event_type)='registry'
				AND (COALESCE(o.occurred_at,j.occurred_at) AT TIME ZONE 'Europe/Moscow')::date = (rep.observed_at AT TIME ZONE 'Europe/Moscow')::date
				AND COALESCE(o.posted_at,j.posted_at) > rep.observed_at)),0))::bigint AS balance,
		COALESCE(sum(p.amount_cents) FILTER (WHERE p.side='credit' AND j.event_type='withdrawal' AND j.occurred_at >= $2),0)::bigint
		- COALESCE(sum(p.amount_cents) FILTER (WHERE p.side='debit' AND o.event_type='withdrawal' AND o.occurred_at >= $2),0)::bigint AS withdrawn
	FROM postings p JOIN journal_entries j ON j.id=p.entry_id JOIN grp ON grp.id=p.card_id
	LEFT JOIN journal_entries o ON o.id=j.reversal_of LEFT JOIN reported rep ON rep.g=grp.g
	WHERE p.account='1100' GROUP BY grp.g, rep.g, rep.observed_cents
), bank_stats AS (
	SELECT c.bank_id, count(*) AS n, count(*) FILTER (WHERE c.status='blocked') AS blocked
	FROM cards c JOIN grp ON grp.id=c.id WHERE c.status='blocked' OR EXISTS (SELECT 1 FROM usage u WHERE u.g=grp.g)
	GROUP BY c.bank_id
)
SELECT c.id, c.mask, b.name, c.bank_id::text, grp.g::text, c.status,
	COALESCE(prev.contact_name,''), COALESCE(prev.contact_phone,''), c.live, c.pan_ciphertext IS NOT NULL,
	(COALESCE(u.recent,0) + COALESCE(pd.recent,0))::int, (COALESCE(u.n,0) + COALESCE(pd.n,0))::int,
	COALESCE(u.turnover,0), COALESCE(mo.withdrawn,0), COALESCE(mo.balance,0), COALESCE(pd.reserved,0), b.withdrawal_limit_cents,
	COALESCE(ad.at, u.first_paid),
	GREATEST(COALESCE(ad.at, u.first_paid), u.last_paid, pd.last_at),
	COALESCE(bs.n,0), COALESCE(bs.blocked,0)
FROM cards c JOIN banks b ON b.id=c.bank_id JOIN grp ON grp.id=c.id
LEFT JOIN usage u ON u.g=grp.g LEFT JOIN pending pd ON pd.g=grp.g LEFT JOIN added ad ON ad.g=grp.g
LEFT JOIN money mo ON mo.g=grp.g LEFT JOIN bank_stats bs ON bs.bank_id=c.bank_id
LEFT JOIN LATERAL (SELECT r.contact_name,r.contact_phone FROM payment_request_rows r JOIN payment_requests p ON p.id=r.request_id
	WHERE r.card_id=c.id AND r.contact_id IS NOT NULL AND p.deleted_at IS NULL ORDER BY p.created_at DESC,p.id DESC,r.row_no DESC LIMIT 1) prev ON true
WHERE `

// loadCardFacts returns active cards with a stored PAN and their bank risk.
func (a *App) loadCardFacts(now time.Time) ([]cardFacts, error) {
	rows, e := a.db.Query(cardFactsQuery+requestableStatusSQL("c.", now)+" ORDER BY c.id", now.Add(-7*24*time.Hour), moscowMonthStart(now), int64(suggestExpectedPayment))
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	all := []cardFacts{}
	for rows.Next() {
		var c cardFacts
		if e = rows.Scan(&c.ID, &c.Mask, &c.Bank, &c.BankID, &c.Group, &c.Status, &c.FullName, &c.Phone, &c.Live, &c.PanSaved,
			&c.Recent, &c.GroupUses, &c.TurnoverCents, &c.WithdrawnMonthCents, &c.Balance, &c.ReservedCents, &c.LimitCents,
			&c.AddedAt, &c.LastActivity, &c.bankN, &c.bankBlocked); e != nil {
			return nil, e
		}
		if !c.PanSaved {
			path, pathErr := vaultPath(c.ID)
			if _, statErr := os.Stat(path); pathErr != nil || statErr != nil {
				continue
			}
		}
		all = append(all, c)
	}
	if e = rows.Err(); e != nil {
		return nil, e
	}
	// The global rate needs every bank, including banks without active cards.
	var totalN, totalBlocked float64
	if e = a.db.QueryRow(`SELECT count(*), count(*) FILTER (WHERE status='blocked') FROM cards c
		WHERE status='blocked' OR EXISTS (SELECT 1 FROM registry_rows rr JOIN registries r ON r.id=rr.registry_id
		JOIN cards x ON x.id=rr.card_id WHERE r.status='posted' AND COALESCE(x.physical_card_id,x.id)=COALESCE(c.physical_card_id,c.id))`).Scan(&totalN, &totalBlocked); e != nil {
		return nil, e
	}
	global := (totalBlocked + 1) / (totalN + 2)
	monthEnd := lastMonthDay(now)
	for i := range all {
		c := &all[i]
		c.MonthEnd = monthEnd
		rate := (c.bankBlocked + suggestBankPrior*global) / (c.bankN + suggestBankPrior)
		c.bankRatio = rate / global
		ageWeeks := 0.0
		if c.AddedAt.Valid {
			ageWeeks = math.Max(now.Sub(c.AddedAt.Time).Hours()/24/7, 0)
		}
		c.base = math.Log(c.bankRatio) + suggestRecentWeight*float64(c.Recent) +
			suggestTurnoverWeight*float64(c.TurnoverCents)/1e8 + suggestAgeWeight*ageWeeks
	}
	return all, nil
}

func (a *App) suggestRequestCards(w http.ResponseWriter, r *http.Request, u User) {
	if r.Method != http.MethodGet || !a.require(w, u, "chief", "operator") {
		return
	}
	count, e := strconv.Atoi(r.URL.Query().Get("count"))
	if e != nil || count < 1 || count > 500 {
		fail(w, 400, errors.New("укажите количество карт от 1 до 500"))
		return
	}
	items, stats, e := a.cardSuggestions(appNow(), count)
	if e != nil {
		fail(w, 500, e)
		return
	}
	stats["items"], stats["requested"], stats["weekly_cap"], stats["stale_days"] = items, count, suggestWeeklyCap, suggestStaleDays
	respond(w, 200, stats)
}

func cardMarkers(c cardFacts, now time.Time) M {
	out := M{"live": c.Live, "live_used": c.Live && c.GroupUses > 0, "stale": c.stale(now), "limit_headroom": nil, "limit_reserved": nil, "withdrawal_limit": nil}
	if headroom, ok := c.limitHeadroom(); ok {
		if headroom < 0 {
			headroom = 0
		}
		out["limit_headroom"], out["withdrawal_limit"] = rub(headroom), rub(c.LimitCents.Int64)
		free, _ := c.freeHeadroom()
		out["limit_reserved"] = rub(c.ReservedCents)
		out["limit_blocked"] = free < suggestExpectedPayment && !c.MonthEnd
	}
	out["month_end"] = c.MonthEnd
	out["status_limit"] = c.Status == "limit"
	if c.AddedAt.Valid {
		out["age_days"] = int(math.Max(now.Sub(c.AddedAt.Time).Hours()/24, 0))
	}
	return out
}

func (a *App) cardSuggestions(now time.Time, count int) ([]M, M, error) {
	all, e := a.loadCardFacts(now)
	if e != nil {
		return nil, nil, e
	}
	skipped := map[string]int{"stale": 0, "live_used": 0, "limit": 0, "recent": 0}
	eligible := []cardFacts{}
	for _, c := range all {
		// A card is counted under its first reason only, in the order above.
		if reasons := c.blockers(now); len(reasons) > 0 {
			skipped[reasons[0]]++
			continue
		}
		eligible = append(eligible, c)
	}
	sort.SliceStable(eligible, func(i, j int) bool {
		if eligible[i].base != eligible[j].base {
			return eligible[i].base < eligible[j].base
		}
		return eligible[i].ID < eligible[j].ID
	})
	// Greedy pick: each card already taken from a bank makes the next one from
	// it less attractive; one balance group is used once.
	picked, perBank, usedGroup := []cardFacts{}, map[string]int{}, map[string]bool{}
	for len(picked) < count {
		best, bestScore := -1, math.Inf(1)
		for i, c := range eligible {
			if usedGroup[c.Group] {
				continue
			}
			if score := c.base + suggestSameBankWeight*float64(perBank[c.BankID]); score < bestScore {
				best, bestScore = i, score
			}
		}
		if best < 0 {
			break
		}
		c := eligible[best]
		picked = append(picked, c)
		perBank[c.BankID]++
		usedGroup[c.Group] = true
	}
	out := make([]M, 0, len(picked))
	for _, c := range picked {
		level, reasons := cardRiskLevel(c)
		out = append(out, M{"id": c.ID, "mask": c.Mask, "bank": c.Bank, "full_name": c.FullName, "phone": c.Phone, "risk": level, "reasons": reasons, "recent_payments": c.Recent, "markers": cardMarkers(c, now)})
	}
	groups := map[string]bool{}
	for _, c := range eligible {
		groups[c.Group] = true
	}
	return out, M{"eligible": len(groups), "skipped_recent": skipped["recent"], "skipped_stale": skipped["stale"], "skipped_live": skipped["live_used"], "skipped_limit": skipped["limit"]}, nil
}

// Card usage for the request form. Counted per card number (what a merchant
// pays to), from posted registry rows only. Owner decision 27.11.2026: chief and
// operator both see these sums in the request form.
const requestCardStatsQuery = `SELECT rr.card_id::text,
	COALESCE(sum(rr.amount_cents),0)::bigint, count(*)::int, count(DISTINCT r.merchant_id)::int,
	count(*) FILTER (WHERE r.merchant_id::text=$1)::int,
	max(COALESCE(r.payment_date, (r.confirmed_at AT TIME ZONE 'Europe/Moscow')::date))::text
FROM registry_rows rr JOIN registries r ON r.id=rr.registry_id JOIN cards c ON c.id=rr.card_id
WHERE r.status='posted' AND rr.amount_cents IS NOT NULL AND c.status IN ('active','limit')
GROUP BY rr.card_id`

func (a *App) requestCardStats(w http.ResponseWriter, r *http.Request, u User) {
	if r.Method != http.MethodGet || !a.require(w, u, "chief", "operator") {
		return
	}
	merchantID := r.URL.Query().Get("merchant_id")
	if merchantID != "" && !validID(merchantID) {
		fail(w, 400, errors.New("неверный мерчант"))
		return
	}
	rows, e := a.db.Query(requestCardStatsQuery, merchantID)
	if e != nil {
		fail(w, 500, e)
		return
	}
	defer rows.Close()
	out := M{}
	for rows.Next() {
		var cardID string
		var cents int64
		var payments, merchants, fromMerchant int
		var last sql.NullString
		if e = rows.Scan(&cardID, &cents, &payments, &merchants, &fromMerchant, &last); e != nil {
			fail(w, 500, e)
			return
		}
		out[cardID] = M{"turnover": rub(cents), "payments": payments, "counterparties": merchants, "merchant_payments": fromMerchant, "last_payment": last.String}
	}
	if e = rows.Err(); e != nil {
		fail(w, 500, e)
		return
	}
	now := appNow()
	facts, e := a.loadCardFacts(now)
	if e != nil {
		fail(w, 500, e)
		return
	}
	markers := M{}
	for _, c := range facts {
		markers[c.ID] = cardMarkers(c, now)
	}
	respond(w, 200, M{"cards": out, "markers": markers, "turnover_watch": suggestHighTurnover, "stale_days": suggestStaleDays, "expected_payment": rub(suggestExpectedPayment)})
}
