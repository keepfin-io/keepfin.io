package market

import (
	"strings"
	"time"
	_ "time/tzdata" // Exchange calendars must not depend on the container's zoneinfo.
)

const (
	dateLayout = "2006-01-02"
	// settleDelay leaves providers time to publish the official close.
	settleDelay = 30 * time.Minute
	// lateWindow is how long after the expected publication a missing close is
	// re-checked hourly before the worker assumes a holiday and waits for the
	// next session.
	lateWindow = 6 * time.Hour
)

type clock struct{ hour, minute int }

// session describes when an exchange trades, in its own time zone. Holidays are
// not modelled: a session that produces no close is detected by the sync worker.
type session struct {
	zone        *time.Location
	open, close clock
	// continuous sessions trade all day on trading days (FX, crypto).
	continuous bool
	// everyDay sessions also trade on weekends (crypto).
	everyDay bool
}

func mustZone(name string) *time.Location {
	zone, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return zone
}

var (
	newYork  = mustZone("America/New_York")
	sessions = map[string]session{
		"US":    {zone: newYork, open: clock{9, 30}, close: clock{16, 0}},
		"IS":    {zone: mustZone("Europe/Istanbul"), open: clock{10, 0}, close: clock{18, 10}},
		"LSE":   {zone: mustZone("Europe/London"), open: clock{8, 0}, close: clock{16, 35}},
		"XETRA": {zone: mustZone("Europe/Berlin"), open: clock{9, 0}, close: clock{17, 35}},
		"F":     {zone: mustZone("Europe/Berlin"), open: clock{8, 0}, close: clock{20, 0}},
		"PA":    {zone: mustZone("Europe/Paris"), open: clock{9, 0}, close: clock{17, 35}},
		"AS":    {zone: mustZone("Europe/Amsterdam"), open: clock{9, 0}, close: clock{17, 35}},
		"BR":    {zone: mustZone("Europe/Brussels"), open: clock{9, 0}, close: clock{17, 35}},
		"MC":    {zone: mustZone("Europe/Madrid"), open: clock{9, 0}, close: clock{17, 35}},
		"SW":    {zone: mustZone("Europe/Zurich"), open: clock{9, 0}, close: clock{17, 30}},
		"TO":    {zone: mustZone("America/Toronto"), open: clock{9, 30}, close: clock{16, 0}},
		// FX trades around the clock on weekdays; daily bars close at 17:00 New York.
		"FOREX": {zone: newYork, close: clock{17, 0}, continuous: true},
		// Crypto trades every day; daily bars close at midnight UTC.
		"CC": {zone: time.UTC, close: clock{24, 0}, continuous: true, everyDay: true},
	}
	// Unknown exchanges refresh once per weekday after the main Asian, European
	// and American sessions have closed.
	fallbackSession = session{zone: time.UTC, open: clock{0, 0}, close: clock{22, 0}}
)

// exchangeOf returns the exchange suffix of a Keepfin symbol (AAPL.US -> US).
func exchangeOf(symbol string) string {
	if i := strings.LastIndex(symbol, "."); i > 0 && i < len(symbol)-1 {
		return strings.ToUpper(symbol[i+1:])
	}
	return "US"
}

func sessionOf(symbol string) session {
	if s, ok := sessions[exchangeOf(symbol)]; ok {
		return s
	}
	return fallbackSession
}

func isFX(symbol string) bool { return exchangeOf(symbol) == "FOREX" }

func (s session) tradingDay(day time.Time) bool {
	if s.everyDay {
		return true
	}
	weekday := day.Weekday()
	return weekday != time.Saturday && weekday != time.Sunday
}

// at returns the wall-clock time c on day's local date. Building the time from
// its fields keeps the result correct across daylight saving changes.
func (s session) at(day time.Time, c clock) time.Time {
	y, m, d := day.In(s.zone).Date()
	return time.Date(y, m, d, c.hour, c.minute, 0, 0, s.zone)
}

// lastClose returns the local date and time of the latest close at or before now.
func (s session) lastClose(now time.Time) (string, time.Time) {
	local := now.In(s.zone)
	for i := 0; i < 14; i++ {
		day := local.AddDate(0, 0, -i)
		if !s.tradingDay(day) {
			continue
		}
		if c := s.at(day, s.close); !c.After(now) {
			return day.Format(dateLayout), c
		}
	}
	return "", time.Time{}
}

// nextClose returns the first close strictly after now.
func (s session) nextClose(now time.Time) time.Time {
	local := now.In(s.zone)
	for i := 0; i < 14; i++ {
		day := local.AddDate(0, 0, i)
		if !s.tradingDay(day) {
			continue
		}
		if c := s.at(day, s.close); c.After(now) {
			return c
		}
	}
	return now.Add(24 * time.Hour)
}

func (s session) isOpen(now time.Time) bool {
	local := now.In(s.zone)
	if !s.tradingDay(local) {
		return false
	}
	if s.continuous {
		return true
	}
	return !now.Before(s.at(local, s.open)) && now.Before(s.at(local, s.close))
}

// nextOpen returns the first session open strictly after now.
func (s session) nextOpen(now time.Time) time.Time {
	local := now.In(s.zone)
	for i := 0; i < 14; i++ {
		day := local.AddDate(0, 0, i)
		if !s.tradingDay(day) {
			continue
		}
		if o := s.at(day, s.open); o.After(now) {
			return o
		}
	}
	return now.Add(24 * time.Hour)
}

// nextDailySync is the first close-plus-delay time strictly after now. delay
// is how long the provider takes to publish a close (settleDelay by default).
func nextDailySync(symbol string, now time.Time, delay time.Duration) time.Time {
	return sessionOf(symbol).nextClose(now.Add(-delay)).Add(delay)
}

// expectedClose returns the latest session date whose close should already be
// published, and when it became due.
func expectedClose(symbol string, now time.Time, delay time.Duration) (string, time.Time) {
	day, closedAt := sessionOf(symbol).lastClose(now.Add(-delay))
	return day, closedAt.Add(delay)
}

// dailyAfter schedules the next daily sync after a successful fetch. A missing
// close is re-checked hourly for a while (late provider data), then treated as
// a holiday.
func dailyAfter(symbol, lastPriceDate string, now time.Time, delay time.Duration) time.Time {
	expected, dueAt := expectedClose(symbol, now, delay)
	if lastPriceDate < expected && now.Sub(dueAt) < lateWindow {
		return now.Add(time.Hour)
	}
	return nextDailySync(symbol, now, delay)
}

// nextQuote schedules the next intraday quote: interval later while the
// exchange is open, otherwise shortly after it opens again.
func nextQuote(symbol string, now time.Time, interval time.Duration) time.Time {
	s := sessionOf(symbol)
	if s.isOpen(now) {
		return now.Add(interval)
	}
	return s.nextOpen(now).Add(time.Minute)
}

// sessionDate is the exchange-local trading date of an instant.
func sessionDate(symbol string, t time.Time) string {
	return t.In(sessionOf(symbol).zone).Format(dateLayout)
}
