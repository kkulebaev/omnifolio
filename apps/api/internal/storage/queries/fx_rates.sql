-- name: UpsertFxRate :exec
INSERT INTO fx_rates (date, from_ccy, to_ccy, rate)
VALUES ($1, $2, $3, $4)
ON CONFLICT (date, from_ccy, to_ccy) DO UPDATE SET rate = EXCLUDED.rate;

-- name: UpsertFxRates :exec
-- The arrays are parallel and (date, from_ccy, to_ccy) must be unique within
-- the batch: ON CONFLICT cannot update the same row twice. ORDER BY keeps the
-- lock order stable so overlapping batches don't deadlock.
INSERT INTO fx_rates (date, from_ccy, to_ccy, rate)
SELECT v.date, v.from_ccy, v.to_ccy, v.rate
FROM (
    SELECT
        unnest(@dates::date[]) AS date,
        unnest(@from_ccys::text[]) AS from_ccy,
        unnest(@to_ccys::text[]) AS to_ccy,
        unnest(@rates::numeric[]) AS rate
) v
ORDER BY v.date, v.from_ccy, v.to_ccy
ON CONFLICT (date, from_ccy, to_ccy) DO UPDATE SET rate = EXCLUDED.rate;

-- name: GetLatestFxRate :one
SELECT date, from_ccy, to_ccy, rate
FROM fx_rates
WHERE from_ccy = $1 AND to_ccy = $2
ORDER BY date DESC
LIMIT 1;

-- Prefers the latest rate on or before @at; falls back to the nearest later
-- one so flows older than the stored FX history still convert.
-- name: GetFxRateAt :one
SELECT date, from_ccy, to_ccy, rate
FROM fx_rates
WHERE from_ccy = @from_ccy AND to_ccy = @to_ccy
ORDER BY (date > @at::date), ABS(date - @at::date)
LIMIT 1;
