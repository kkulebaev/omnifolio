package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/kkulebaev/omnifolio/api/internal/instrument"
	"github.com/kkulebaev/omnifolio/api/internal/storage"
	"github.com/kkulebaev/omnifolio/api/internal/testutil"
)

func setupAdmin(t *testing.T) (*adminHandlers, *storage.Queries) {
	t.Helper()
	pool := testutil.NewRawPool(t)
	if err := storage.Migrate(context.Background(), pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	q := storage.New(pool)
	return &adminHandlers{deps: Deps{Queries: q, Instrument: instrument.NewService(q), Logger: slog.New(slog.DiscardHandler)}}, q
}

func postJSON(t *testing.T, h http.HandlerFunc, body any, out any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(raw))))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
		t.Fatal(err)
	}
}

func TestSeedInstruments_CreatesMissingAndKeepsExisting(t *testing.T) {
	ctx := context.Background()
	a, q := setupAdmin(t)
	existing, err := a.deps.Instrument.CreateOrGet(ctx, instrument.CreateInput{
		Ticker: "AAPL", AssetClass: instrument.AssetClassUSStock, Currency: "USD", Name: "Apple",
	})
	if err != nil {
		t.Fatal(err)
	}

	req := adminSeedInstrumentsRequest{Items: []adminSeedInstrument{
		{Ticker: " aapl ", Name: "Renamed", Currency: "USD", AssetClass: "us_stock"},
		{Ticker: "BAD", Name: "Bad", Currency: "not-a-ccy", AssetClass: "us_stock"},
		{Ticker: "aapl", Name: "Apple token", Currency: "USDT", AssetClass: "crypto"},
		{Ticker: "NEW", Name: "New", Currency: "usd", AssetClass: "us_stock"},
		{Ticker: "new", Name: "New again", Currency: "USD", AssetClass: "us_stock"},
	}}
	// The second pass covers a re-seed over an already populated catalog.
	for range 2 {
		var resp adminSeedInstrumentsResponse
		postJSON(t, a.seedInstruments, req, &resp)
		if resp.Processed != 4 || resp.Failed != 1 || len(resp.Errors) != 1 || !strings.HasPrefix(resp.Errors[0], "BAD:") {
			t.Fatalf("resp = %+v, want processed 4 and only BAD failed", resp)
		}
	}

	list, err := a.deps.Instrument.List(ctx, uuid.Nil, instrument.ListInput{Scope: instrument.ScopeGlobal, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if list.Total != 3 {
		t.Errorf("catalog size = %d, want 3", list.Total)
	}
	got, err := q.GetInstrumentByID(ctx, existing.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "Apple" {
		t.Errorf("existing name = %q, want it untouched", got.Name)
	}
}

func TestUpsertPrices_BadRowsDoNotAbortBatch(t *testing.T) {
	ctx := context.Background()
	a, q := setupAdmin(t)
	svc := instrument.NewService(q)
	ids := map[string]uuid.UUID{}
	for _, ticker := range []string{"AAA", "BBB", "HUGE"} {
		in, err := svc.CreateOrGet(ctx, instrument.CreateInput{
			Ticker: ticker, AssetClass: instrument.AssetClassUSStock, Currency: "USD", Name: ticker,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids[ticker] = in.ID
	}
	unknown := uuid.Must(uuid.NewV7())

	var resp adminUpsertPricesResponse
	postJSON(t, a.upsertPrices, adminUpsertPricesRequest{Prices: []adminPriceItem{
		{InstrumentID: ids["AAA"], Price: "1"},
		{InstrumentID: ids["BBB"], Price: "0.00001234"},
		{InstrumentID: ids["AAA"], Price: "2.5"},
		{InstrumentID: ids["HUGE"], Price: "1000000000000"},
		{InstrumentID: ids["HUGE"], Price: "abc"},
		{InstrumentID: unknown, Price: "3"},
	}}, &resp)

	if resp.Updated != 2 || resp.Failed != 3 || len(resp.Errors) != 3 {
		t.Errorf("resp = %+v, want updated 2, failed 3", resp)
	}
	for ticker, want := range map[string]string{"AAA": "2.5", "BBB": "0.00001234"} {
		p, err := q.GetPrice(ctx, ids[ticker])
		if err != nil {
			t.Fatalf("%s: %v", ticker, err)
		}
		if !p.Price.Equal(decimal.RequireFromString(want)) {
			t.Errorf("%s price = %s, want %s", ticker, p.Price, want)
		}
	}

	postJSON(t, a.upsertPrices, adminUpsertPricesRequest{Prices: []adminPriceItem{
		{InstrumentID: ids["AAA"], Price: "7"},
	}}, &resp)
	p, err := q.GetPrice(ctx, ids["AAA"])
	if err != nil {
		t.Fatal(err)
	}
	if !p.Price.Equal(decimal.NewFromInt(7)) {
		t.Errorf("AAA price after second batch = %s, want 7", p.Price)
	}
}

func TestUpsertFXRates_BadRowsDoNotAbortBatch(t *testing.T) {
	ctx := context.Background()
	a, q := setupAdmin(t)

	var resp adminUpsertFXResponse
	postJSON(t, a.upsertFXRates, adminUpsertFXRequest{Rates: []adminFXRateItem{
		{Date: "2026-12-24", FromCcy: "usd", ToCcy: "RUB", Rate: "80"},
		{Date: "2026-12-25", FromCcy: "USD", ToCcy: "RUB", Rate: "81"},
		{Date: "2026-12-25", FromCcy: "usd", ToCcy: "rub", Rate: "82.5"},
		{Date: "25.12.2026", FromCcy: "EUR", ToCcy: "RUB", Rate: "90"},
		{Date: "2026-12-25", FromCcy: "EUR", ToCcy: "RUB", Rate: "10000000000"},
		{Date: "2026-12-25", FromCcy: "TOOLONGCCY", ToCcy: "RUB", Rate: "1"},
	}}, &resp)

	if resp.Updated != 2 || resp.Failed != 3 || len(resp.Errors) != 3 {
		t.Errorf("resp = %+v, want updated 2, failed 3", resp)
	}
	for day, want := range map[int]string{24: "80", 25: "82.5"} {
		r, err := q.GetFxRateAt(ctx, storage.GetFxRateAtParams{
			FromCcy: "USD", ToCcy: "RUB",
			At: pgtype.Date{Time: time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC), Valid: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !r.Rate.Equal(decimal.RequireFromString(want)) {
			t.Errorf("rate on day %d = %s, want %s", day, r.Rate, want)
		}
	}
}
