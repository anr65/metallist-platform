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

// Pilot values from the 24.11.2026 block analysis. They only rank and skip
// cards in a recommendation; they are not approved hard limits
// (docs/to-be/cards-and-limits.md, docs/open-questions.md).
const (
	suggestWeeklyCap      = 2       // payments (posted + open requests) per balance group in 7 days
	suggestBankPrior      = 10.0    // pseudo-cards pulling a bank's block rate to the global rate
	suggestRecentWeight   = 0.693   // ln 2: each recent payment roughly doubles the risk
	suggestTurnoverWeight = 0.693   // ln 2 per 1 000 000 ₽ of lifetime turnover
	suggestSameBankWeight = 0.405   // ln 1.5: spread one request across banks
	suggestHighBankRatio  = 1.5     // smoothed bank block rate at least 1.5x the global rate
	suggestHighTurnover   = 2000000 // ₽, the range with the highest observed block rate
)

type suggestCandidate struct {
	ID, Mask, Bank, BankID, Group, FullName, Phone string
	Recent                                         int
	TurnoverCents                                  int64
	LastPayment                                    sql.NullTime
	bankRatio, base                                float64
}

func cardRiskLevel(c suggestCandidate) (string, []string) {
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
	switch {
	case score >= 2:
		return "high", reasons
	case score == 1:
		return "medium", reasons
	}
	return "low", reasons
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
	items, stats, e := a.cardSuggestions(time.Now(), count)
	if e != nil {
		fail(w, 500, e)
		return
	}
	respond(w, 200, M{"items": items, "requested": count, "eligible": stats["eligible"], "skipped_recent": stats["skipped_recent"], "weekly_cap": suggestWeeklyCap})
}

// Usage is counted per balance group: a virtual card shares its plastic card's
// bank account, so the bank sees their payments together.
const suggestQuery = `WITH grp AS (
	SELECT id, COALESCE(physical_card_id, id) AS g FROM cards
), posted AS (
	SELECT grp.g, rr.amount_cents, COALESCE(r.payment_date::timestamptz, r.confirmed_at) AS paid_at
	FROM registry_rows rr JOIN registries r ON r.id=rr.registry_id JOIN grp ON grp.id=rr.card_id
	WHERE r.status='posted' AND rr.amount_cents IS NOT NULL
), pending AS (
	SELECT grp.g, count(*) AS n FROM payment_request_rows pr JOIN payment_requests p ON p.id=pr.request_id JOIN grp ON grp.id=pr.card_id
	WHERE p.deleted_at IS NULL AND p.created_at >= $1
	  AND NOT EXISTS (SELECT 1 FROM registries x WHERE x.payment_request_id=p.id AND x.status<>'deleted')
	GROUP BY grp.g
), usage AS (
	SELECT g, COALESCE(sum(amount_cents),0)::bigint AS turnover, count(*) FILTER (WHERE paid_at >= $1) AS recent, max(paid_at) AS last_paid
	FROM posted GROUP BY g
), bank_stats AS (
	SELECT c.bank_id, count(*) AS n, count(*) FILTER (WHERE c.status='blocked') AS blocked
	FROM cards c WHERE c.status='blocked' OR EXISTS (SELECT 1 FROM grp JOIN usage u ON u.g=grp.g WHERE grp.id=c.id)
	GROUP BY c.bank_id
)
SELECT c.id, c.mask, b.name, c.bank_id::text, grp.g::text,
	COALESCE(prev.contact_name,''), COALESCE(prev.contact_phone,''),
	(COALESCE(u.recent,0) + COALESCE(pd.n,0))::int, COALESCE(u.turnover,0), u.last_paid,
	COALESCE(bs.n,0), COALESCE(bs.blocked,0), c.pan_ciphertext IS NOT NULL
FROM cards c JOIN banks b ON b.id=c.bank_id JOIN grp ON grp.id=c.id
LEFT JOIN usage u ON u.g=grp.g LEFT JOIN pending pd ON pd.g=grp.g LEFT JOIN bank_stats bs ON bs.bank_id=c.bank_id
LEFT JOIN LATERAL (SELECT r.contact_name,r.contact_phone FROM payment_request_rows r JOIN payment_requests p ON p.id=r.request_id
	WHERE r.card_id=c.id AND r.contact_id IS NOT NULL AND p.deleted_at IS NULL ORDER BY p.created_at DESC,p.id DESC,r.row_no DESC LIMIT 1) prev ON true
WHERE c.status='active'
ORDER BY c.id`

func (a *App) cardSuggestions(now time.Time, count int) ([]M, M, error) {
	rows, e := a.db.Query(suggestQuery, now.Add(-7*24*time.Hour))
	if e != nil {
		return nil, nil, e
	}
	defer rows.Close()
	all := []suggestCandidate{}
	bankN, bankBlocked := map[string]float64{}, map[string]float64{}
	for rows.Next() {
		var c suggestCandidate
		var n, blocked int
		var panInDB bool
		if e = rows.Scan(&c.ID, &c.Mask, &c.Bank, &c.BankID, &c.Group, &c.FullName, &c.Phone, &c.Recent, &c.TurnoverCents, &c.LastPayment, &n, &blocked, &panInDB); e != nil {
			return nil, nil, e
		}
		if !panInDB {
			path, pathErr := vaultPath(c.ID)
			if _, statErr := os.Stat(path); pathErr != nil || statErr != nil {
				continue
			}
		}
		bankN[c.BankID], bankBlocked[c.BankID] = float64(n), float64(blocked)
		all = append(all, c)
	}
	if e = rows.Err(); e != nil {
		return nil, nil, e
	}
	// The global rate needs every bank, including banks without active cards.
	var totalN, totalBlocked float64
	if e = a.db.QueryRow(`SELECT count(*), count(*) FILTER (WHERE status='blocked') FROM cards c
		WHERE status='blocked' OR EXISTS (SELECT 1 FROM registry_rows rr JOIN registries r ON r.id=rr.registry_id
		JOIN cards x ON x.id=rr.card_id WHERE r.status='posted' AND COALESCE(x.physical_card_id,x.id)=COALESCE(c.physical_card_id,c.id))`).Scan(&totalN, &totalBlocked); e != nil {
		return nil, nil, e
	}
	global := (totalBlocked + 1) / (totalN + 2)
	eligible, skipped := []suggestCandidate{}, 0
	for _, c := range all {
		rate := (bankBlocked[c.BankID] + suggestBankPrior*global) / (bankN[c.BankID] + suggestBankPrior)
		c.bankRatio = rate / global
		c.base = math.Log(c.bankRatio) + suggestRecentWeight*float64(c.Recent) + suggestTurnoverWeight*float64(c.TurnoverCents)/1e8
		if c.Recent >= suggestWeeklyCap {
			skipped++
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
	// Greedy pick: each card already taken from a bank or balance group makes
	// the next one from it less attractive; one balance group is used once.
	picked, perBank, usedGroup := []suggestCandidate{}, map[string]int{}, map[string]bool{}
	for len(picked) < count {
		best := -1
		bestScore := math.Inf(1)
		for i, c := range eligible {
			if usedGroup[c.Group] {
				continue
			}
			score := c.base + suggestSameBankWeight*float64(perBank[c.BankID])
			if score < bestScore {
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
		out = append(out, M{"id": c.ID, "mask": c.Mask, "bank": c.Bank, "full_name": c.FullName, "phone": c.Phone, "risk": level, "reasons": reasons, "recent_payments": c.Recent})
	}
	groups := map[string]bool{}
	for _, c := range eligible {
		groups[c.Group] = true
	}
	return out, M{"eligible": len(groups), "skipped_recent": skipped}, nil
}

// Card usage for the request form. Counted per card number (what a merchant
// pays to), from posted registry rows only. Owner decision 27.11.2026: chief and
// operator both see these sums in the request form.
const requestCardStatsQuery = `SELECT rr.card_id::text,
	COALESCE(sum(rr.amount_cents),0)::bigint, count(*)::int, count(DISTINCT r.merchant_id)::int,
	count(*) FILTER (WHERE r.merchant_id::text=$1)::int,
	max(COALESCE(r.payment_date, (r.confirmed_at AT TIME ZONE 'Europe/Moscow')::date))::text
FROM registry_rows rr JOIN registries r ON r.id=rr.registry_id JOIN cards c ON c.id=rr.card_id
WHERE r.status='posted' AND rr.amount_cents IS NOT NULL AND c.status='active'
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
	respond(w, 200, M{"cards": out, "turnover_watch": suggestHighTurnover})
}
