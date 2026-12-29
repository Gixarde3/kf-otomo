package config

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Retention is how long the sweep keeps each kind of row (README "Retention"). Zero keeps it.
type Retention struct {
	// Idempotency is ECONOMY_RETENTION_IDEMPOTENCY: replay records. A key older than this is
	// forgotten, so the same key would run again; a year is far past any honest retry.
	Idempotency time.Duration
	// Budgets is ECONOMY_RETENTION_BUDGETS: the rolling-window rows behind faucet ceilings and
	// reward budgets. The sweep never deletes a row a configured window still counts.
	Budgets time.Duration
	// MatchRecords is ECONOMY_RETENTION_MATCH_RECORDS: match claims, match reports and the
	// reports of settled peer-hosted matches.
	MatchRecords time.Duration
}

// retentionVar parses key as a non-negative Go duration; 0 means keep.
func retentionVar(key string, def time.Duration, problems *[]string) time.Duration {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	if raw == "0" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a non-negative duration (0 keeps the rows)", key, raw))
		return def
	}
	return d
}

// boolVar parses key as a boolean.
func boolVar(key string, def bool, problems *[]string) bool {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		*problems = append(*problems, fmt.Sprintf("%s %q is not a boolean", key, raw))
		return def
	}
	return b
}

// parseSpendCaps parses ECONOMY_MINOR_SPEND_CAPS, "currency=amount,currency=amount". Empty is no
// caps. A currency named twice, an empty name or an amount that is not a non-negative integer is
// refused; every problem is reported at once. Whether the currency exists is the rules' business
// and the rules reload, so an unknown currency is accepted and simply never spent.
func parseSpendCaps(raw string) (map[string]int64, error) {
	out := map[string]int64{}
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	var bad []string
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		name, amount, ok := strings.Cut(entry, "=")
		name, amount = strings.TrimSpace(name), strings.TrimSpace(amount)
		if !ok || name == "" || amount == "" {
			bad = append(bad, fmt.Sprintf("%q is not currency=amount", entry))
			continue
		}
		n, err := strconv.ParseInt(amount, 10, 64)
		if err != nil || n < 0 {
			bad = append(bad, fmt.Sprintf("%q: the amount must be a non-negative integer in minor units", entry))
			continue
		}
		if _, dup := out[name]; dup {
			bad = append(bad, fmt.Sprintf("currency %q is named twice", name))
			continue
		}
		out[name] = n
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return nil, fmt.Errorf("ECONOMY_MINOR_SPEND_CAPS: %s", strings.Join(bad, ", "))
	}
	return out, nil
}
