package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/kkulebaev/omnifolio/api/internal/instrument"
	"github.com/kkulebaev/omnifolio/api/internal/storage"
)

type adminHandlers struct {
	deps Deps
}

type adminInstrument struct {
	ID         uuid.UUID `json:"id"`
	Ticker     string    `json:"ticker"`
	AssetClass string    `json:"assetClass"`
	Currency   string    `json:"currency"`
	Name       string    `json:"name"`
}

type adminInstrumentsResponse struct {
	Items []adminInstrument `json:"items"`
}

// listInstruments returns every GLOBAL instrument in a single page so the cron
// service can decide which prices it can refresh. Personal instruments are
// excluded — cron must not touch user-maintained price rows. No pagination —
// the canonical catalog is small (≪10k rows expected).
func (a *adminHandlers) listInstruments(w http.ResponseWriter, r *http.Request) {
	res, err := a.deps.Instrument.List(r.Context(), uuid.Nil, instrument.ListInput{
		Scope: instrument.ScopeGlobal,
		Limit: 10000,
	})
	if err != nil {
		a.deps.Logger.Error("admin: list instruments", "err", err)
		writeAdminError(w, http.StatusInternalServerError, "list failed")
		return
	}
	out := adminInstrumentsResponse{Items: make([]adminInstrument, len(res.Items))}
	for i, x := range res.Items {
		out.Items[i] = adminInstrument{
			ID:         x.ID,
			Ticker:     x.Ticker,
			AssetClass: x.AssetClass,
			Currency:   x.Currency,
			Name:       x.Name,
		}
	}
	writeJSON(w, http.StatusOK, out)
}

type adminSeedInstrument struct {
	Ticker     string `json:"ticker"`
	Name       string `json:"name"`
	Currency   string `json:"currency"`
	AssetClass string `json:"assetClass"`
}

type adminSeedInstrumentsRequest struct {
	Items []adminSeedInstrument `json:"items"`
}

type adminSeedInstrumentsResponse struct {
	Processed int      `json:"processed"`
	Failed    int      `json:"failed"`
	Errors    []string `json:"errors,omitempty"`
}

// seedInstruments idempotently registers a batch of canonical instruments.
// Used by the cron service to keep the catalog in sync with its embedded
// instruments.json. Pre-existing rows
// (matched by LOWER(ticker) + asset_class) are no-ops.
func (a *adminHandlers) seedInstruments(w http.ResponseWriter, r *http.Request) {
	var req adminSeedInstrumentsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeAdminError(w, http.StatusBadRequest, fmt.Sprintf("decode: %v", err))
		return
	}

	inputs := make([]instrument.CreateInput, len(req.Items))
	for i, item := range req.Items {
		inputs[i] = instrument.CreateInput{
			Ticker:     item.Ticker,
			AssetClass: item.AssetClass,
			Currency:   item.Currency,
			Name:       item.Name,
		}
	}
	failed, err := a.deps.Instrument.EnsureGlobal(r.Context(), inputs)
	if err != nil {
		a.deps.Logger.Error("admin: seed instruments", "err", err)
		writeAdminError(w, http.StatusInternalServerError, "seed failed")
		return
	}

	resp := adminSeedInstrumentsResponse{
		Processed: len(req.Items) - len(failed),
		Failed:    len(failed),
	}
	for i, item := range req.Items {
		if err, ok := failed[i]; ok {
			resp.Errors = append(resp.Errors, fmt.Sprintf("%s: %v", item.Ticker, err))
		}
	}
	a.deps.Logger.Info("admin: instruments seeded",
		"processed", resp.Processed, "failed", resp.Failed)
	writeJSON(w, http.StatusOK, resp)
}

type adminPriceItem struct {
	InstrumentID uuid.UUID `json:"instrumentId"`
	Price        string    `json:"price"`
}

type adminUpsertPricesRequest struct {
	Prices []adminPriceItem `json:"prices"`
}

type adminUpsertPricesResponse struct {
	Updated  int      `json:"updated"`
	Failed   int      `json:"failed"`
	Errors   []string `json:"errors,omitempty"`
	Duration string   `json:"duration"`
}

// Exclusive bounds of the integer part in prices.price NUMERIC(20, 8) and
// fx_rates.rate NUMERIC(20, 10). Checked before the write because a single
// overflowing value would fail the whole batch statement.
var (
	maxPrice  = decimal.New(1, 12)
	maxFXRate = decimal.New(1, 10)
)

// maxCcyLen mirrors fx_rates.from_ccy / to_ccy VARCHAR(8).
const maxCcyLen = 8

// upsertPrices writes a batch of (instrument_id, price) tuples to the prices
// table in one statement: a round trip per row made the request outlast the
// cron client's timeout whenever Postgres slowed down. Invalid rows are counted
// as failed and skipped; a database error fails the whole batch.
func (a *adminHandlers) upsertPrices(w http.ResponseWriter, r *http.Request) {
	var req adminUpsertPricesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeAdminError(w, http.StatusBadRequest, fmt.Sprintf("decode: %v", err))
		return
	}
	if len(req.Prices) == 0 {
		writeJSON(w, http.StatusOK, adminUpsertPricesResponse{Duration: "0s"})
		return
	}

	start := time.Now()
	resp := adminUpsertPricesResponse{}
	ctx := r.Context()
	ids := make([]uuid.UUID, 0, len(req.Prices))
	prices := make([]decimal.Decimal, 0, len(req.Prices))
	indexByID := make(map[uuid.UUID]int, len(req.Prices))
	for _, item := range req.Prices {
		price, err := decimal.NewFromString(item.Price)
		if err != nil || price.Sign() < 0 || price.Round(8).GreaterThanOrEqual(maxPrice) {
			resp.Failed++
			resp.Errors = append(resp.Errors, fmt.Sprintf("%s: invalid price %q", item.InstrumentID, item.Price))
			continue
		}
		if i, ok := indexByID[item.InstrumentID]; ok {
			prices[i] = price
			continue
		}
		indexByID[item.InstrumentID] = len(ids)
		ids = append(ids, item.InstrumentID)
		prices = append(prices, price)
	}

	if len(ids) > 0 {
		written, err := a.deps.Queries.UpsertGlobalPrices(ctx, storage.UpsertGlobalPricesParams{
			InstrumentIds: ids,
			Prices:        prices,
		})
		if err != nil {
			a.deps.Logger.Error("admin: upsert prices", "err", err)
			writeAdminError(w, http.StatusInternalServerError, "upsert failed")
			return
		}
		resp.Updated = len(written)
		for _, id := range written {
			delete(indexByID, id)
		}
		for id := range indexByID {
			resp.Failed++
			resp.Errors = append(resp.Errors, fmt.Sprintf("%s: instrument not found or personal", id))
		}
	}
	resp.Duration = time.Since(start).String()
	a.deps.Logger.Info("admin: prices upserted",
		"updated", resp.Updated, "failed", resp.Failed, "duration_ms", time.Since(start).Milliseconds())
	writeJSON(w, http.StatusOK, resp)
}

type adminFXRateItem struct {
	Date    string `json:"date"` // YYYY-MM-DD
	FromCcy string `json:"fromCcy"`
	ToCcy   string `json:"toCcy"`
	Rate    string `json:"rate"`
}

type adminUpsertFXRequest struct {
	Rates []adminFXRateItem `json:"rates"`
}

type adminUpsertFXResponse struct {
	Updated  int      `json:"updated"`
	Failed   int      `json:"failed"`
	Errors   []string `json:"errors,omitempty"`
	Duration string   `json:"duration"`
}

// upsertFXRates writes a batch of (date, from_ccy, to_ccy, rate) tuples to the
// fx_rates table in one statement. Invalid rows are counted as failed and
// skipped; a database error fails the whole batch.
func (a *adminHandlers) upsertFXRates(w http.ResponseWriter, r *http.Request) {
	var req adminUpsertFXRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeAdminError(w, http.StatusBadRequest, fmt.Sprintf("decode: %v", err))
		return
	}
	if len(req.Rates) == 0 {
		writeJSON(w, http.StatusOK, adminUpsertFXResponse{Duration: "0s"})
		return
	}

	start := time.Now()
	resp := adminUpsertFXResponse{}
	ctx := r.Context()
	type rateKey struct {
		date     time.Time
		from, to string
	}
	params := storage.UpsertFxRatesParams{}
	indexByKey := make(map[rateKey]int, len(req.Rates))
	for _, item := range req.Rates {
		date, err := time.Parse("2006-01-02", item.Date)
		if err != nil {
			resp.Failed++
			resp.Errors = append(resp.Errors, fmt.Sprintf("%s/%s: invalid date %q", item.FromCcy, item.ToCcy, item.Date))
			continue
		}
		rate, err := decimal.NewFromString(item.Rate)
		if err != nil || rate.Sign() < 0 || rate.Round(10).GreaterThanOrEqual(maxFXRate) {
			resp.Failed++
			resp.Errors = append(resp.Errors, fmt.Sprintf("%s/%s: invalid rate %q", item.FromCcy, item.ToCcy, item.Rate))
			continue
		}
		key := rateKey{date: date, from: strings.ToUpper(item.FromCcy), to: strings.ToUpper(item.ToCcy)}
		if utf8.RuneCountInString(key.from) > maxCcyLen || utf8.RuneCountInString(key.to) > maxCcyLen {
			resp.Failed++
			resp.Errors = append(resp.Errors, fmt.Sprintf("%s/%s: invalid currency code", item.FromCcy, item.ToCcy))
			continue
		}
		if i, ok := indexByKey[key]; ok {
			params.Rates[i] = rate
			continue
		}
		indexByKey[key] = len(params.Rates)
		params.Dates = append(params.Dates, pgtype.Date{Time: date, Valid: true})
		params.FromCcys = append(params.FromCcys, key.from)
		params.ToCcys = append(params.ToCcys, key.to)
		params.Rates = append(params.Rates, rate)
	}

	if len(params.Rates) > 0 {
		if err := a.deps.Queries.UpsertFxRates(ctx, params); err != nil {
			a.deps.Logger.Error("admin: upsert fx rates", "err", err)
			writeAdminError(w, http.StatusInternalServerError, "upsert failed")
			return
		}
		resp.Updated = len(params.Rates)
	}
	resp.Duration = time.Since(start).String()
	a.deps.Logger.Info("admin: fx rates upserted",
		"updated", resp.Updated, "failed", resp.Failed, "duration_ms", time.Since(start).Milliseconds())
	writeJSON(w, http.StatusOK, resp)
}

type adminRunSnapshotResponse struct {
	Status   string `json:"status"`
	Duration string `json:"duration"`
}

// runSnapshot triggers RunDaily synchronously: iterates over all users and
// upserts today's portfolio_snapshots row. Used to seed history right after
// deploy or to re-run after a fix in Compute (ON CONFLICT DO UPDATE on the
// snapshot table makes repeated calls within the same UTC day idempotent).
func (a *adminHandlers) runSnapshot(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if err := a.deps.Snapshot.RunDaily(r.Context()); err != nil {
		a.deps.Logger.Error("admin: snapshot run failed", "err", err)
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	d := time.Since(start)
	a.deps.Logger.Info("admin: snapshot run ok", "duration_ms", d.Milliseconds())
	writeJSON(w, http.StatusOK, adminRunSnapshotResponse{
		Status:   "ok",
		Duration: d.String(),
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAdminError(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"title":  http.StatusText(status),
		"status": status,
		"detail": detail,
	})
}
