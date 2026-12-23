package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestClaude56CalibrationRates(t *testing.T) {
	rates, err := claudeRateTable()
	if err != nil {
		t.Fatal(err)
	}
	if rates["claude-opus-5-6"] != [5]float64{4, 20, .2, 5, 8} ||
		rates["claude-sonnet-5-6"] != [5]float64{2, 10, .1, 2.5, 4} {
		t.Fatal("incorrect Claude 5.6 rates in the embedded price table")
	}
}

// Only make check-prices and the package targets opt into reading local history.
func TestObservedClaudePrices(t *testing.T) {
	path, ok := os.LookupEnv("QUOTA_PRICE_HISTORY")
	if !ok {
		t.Skip("run make check-prices to audit local history")
	}
	if missing := unpricedClaudeModels(t, path); len(missing) > 0 {
		t.Fatalf("Missing Claude rates in web/pricing.js for %q", missing)
	}
}

func unpricedClaudeModels(t *testing.T, path string) []string {
	t.Helper()
	rates, err := claudeRateTable()
	if err != nil {
		t.Fatal(err)
	}
	db, err := historyDatabase(path, true)
	if err != nil {
		t.Fatal(err)
	}
	if db == nil {
		t.Fatal("No local history database. Set HISTORY_DB to a recorded history.db file.")
	}
	defer db.Close()
	rows, err := db.QueryContext(t.Context(), `SELECT DISTINCT model FROM usage_5m
		WHERE provider='claude' AND success>0 AND model<>?
		AND max(input_tokens,output_tokens,cache_read_tokens,cache_creation_tokens,
			cache_creation_5m_tokens,cache_creation_1h_tokens,extra_read_tokens,extra_write_tokens)>0
		ORDER BY model`, otherModels)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var missing []string
	for rows.Next() {
		var model string
		if err := rows.Scan(&model); err != nil {
			t.Fatal(err)
		}
		if _, ok := rates[model]; !ok {
			missing = append(missing, model)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return missing
}

func TestClaudePriceAuditFiltersHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	store := testHistoryStore(t, path)
	now := time.Now()
	batch := usageBatch{start: now, through: now, seq: 1}
	for i, row := range []struct {
		provider, model string
		totals          usageTotals
	}{
		{"claude", "claude-opus-5-6", usageTotals{Success: 1, Output: 1}},
		{"claude", "claude-sonnet-5-6", usageTotals{Success: 1, Input: 1}},
		{"claude", "claude-new", usageTotals{Success: 1, CacheRead: 1}},
		{"claude", "claude-new", usageTotals{Success: 1, Input: 1}},
		{"claude", "claude-failed", usageTotals{Failed: 1, Output: 1}},
		{"claude", "claude-empty", usageTotals{Success: 1, Total: 50}},
		{"claude", otherModels, usageTotals{Success: 1, Output: 1}},
		{"codex", "other-provider", usageTotals{Success: 1, Input: 1}},
	} {
		k := usageKey{historyBucket(now) - int64(i), row.provider, "a", row.model}
		batch.deltas = append(batch.deltas, usageDelta{key: k, event: usageEvent{Totals: row.totals}})
	}
	if err := store.saveUsage(&batch, now); err != nil {
		t.Fatal(err)
	}
	if got := unpricedClaudeModels(t, path); !slices.Equal(got, []string{"claude-new"}) {
		t.Fatal(got)
	}
}
