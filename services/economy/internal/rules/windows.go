package rules

import "time"

// LongestBudgetWindow is the longest rolling window any faucet ceiling or reward budget in the set
// measures over. The retention sweep keeps every budget row younger than it, so a configured window
// always sees every row it counts, whatever ECONOMY_RETENTION_BUDGETS says. Zero for a nil set.
func (s *Set) LongestBudgetWindow() time.Duration {
	if s == nil {
		return 0
	}
	var longest time.Duration
	for _, c := range s.ceilings {
		longest = max(longest, c.Window)
	}
	if t := s.Trust(); t != nil {
		for _, b := range t.budgets {
			longest = max(longest, b.Window)
		}
	}
	return longest
}
