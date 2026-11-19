package market

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type budgetWindow struct {
	span time.Duration
	max  int
}

// budget counts provider requests in sliding windows so a free plan's hourly
// and daily allowances are never exceeded. Counts are per process: they reset
// on restart, and each replica keeps its own (see MARKET_SYNC_ENABLED).
type budget struct {
	mu      sync.Mutex
	windows []budgetWindow
	calls   []time.Time
	now     func() time.Time
}

func newBudget(windows ...budgetWindow) *budget {
	active := []budgetWindow{}
	for _, w := range windows {
		if w.max > 0 && w.span > 0 {
			active = append(active, w)
		}
	}
	if len(active) == 0 {
		return nil
	}
	return &budget{windows: active, now: time.Now}
}

// take records one request, or returns a rate-limit error that says when the
// next request fits. A nil budget never limits.
func (b *budget) take() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	longest := time.Duration(0)
	for _, w := range b.windows {
		longest = max(longest, w.span)
	}
	kept := b.calls[:0]
	for _, c := range b.calls {
		if now.Sub(c) < longest {
			kept = append(kept, c)
		}
	}
	b.calls = kept
	retryAt := time.Time{}
	for _, w := range b.windows {
		inWindow := 0
		for _, c := range b.calls {
			if now.Sub(c) < w.span {
				inWindow++
			}
		}
		if inWindow >= w.max {
			// The oldest call in the window frees the next slot when it expires.
			freed := b.calls[len(b.calls)-inWindow].Add(w.span)
			if freed.After(retryAt) {
				retryAt = freed
			}
		}
	}
	if !retryAt.IsZero() {
		return &ProviderError{StatusCode: http.StatusTooManyRequests, Budget: true, RetryAt: retryAt}
	}
	b.calls = append(b.calls, now)
	return nil
}

// budgetFromEnv reads <PREFIX>_REQUESTS_PER_HOUR and <PREFIX>_REQUESTS_PER_DAY.
// Unset variables use the defaults; 0 removes that limit.
func budgetFromEnv(prefix string, perHour, perDay int) *budget {
	read := func(name string, fallback int) int {
		raw := strings.TrimSpace(os.Getenv(name))
		if raw == "" {
			return fallback
		}
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 {
			log.Printf("%s must be a non-negative whole number; using %d", name, fallback)
			return fallback
		}
		return value
	}
	return newBudget(
		budgetWindow{time.Hour, read(fmt.Sprintf("%s_REQUESTS_PER_HOUR", prefix), perHour)},
		budgetWindow{24 * time.Hour, read(fmt.Sprintf("%s_REQUESTS_PER_DAY", prefix), perDay)},
	)
}
