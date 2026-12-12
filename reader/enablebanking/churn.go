package enablebanking

import (
	"log/slog"
	"math"
	"sync"
	"time"
)

// idChurnTracker remembers which transaction IDs each account returned in its
// last successful fetch. Comparing consecutive fetches shows when a booking
// gets its final ID and how long after its booking date that happens, which
// is the evidence needed to choose a YNAB_DELAY.
//
// The tracker lives as long as the Reader, so it only sees runs made by the
// same process. A nil tracker records nothing.
type idChurnTracker struct {
	mu   sync.Mutex
	prev map[string]map[string]string // account -> transaction ID -> booking date
}

func newIDChurnTracker() *idChurnTracker {
	return &idChurnTracker{prev: make(map[string]map[string]string)}
}

// observe stores the current IDs for account and logs each ID that appeared
// or disappeared since the previous call. Only ID and booking date are logged,
// never remittance text or amounts. The first call for an account logs nothing
// because there is nothing to compare against.
func (c *idChurnTracker) observe(logger *slog.Logger, account string, current map[string]string, now time.Time) {
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	previous, seen := c.prev[account]
	c.prev[account] = current
	if !seen {
		return
	}

	for id, bookingDate := range current {
		if _, ok := previous[id]; !ok {
			logger.Info("transaction id appeared",
				"id", id,
				"booking_date", bookingDate,
				"hours_since_booking", hoursSinceBooking(bookingDate, now),
			)
		}
	}
	for id, bookingDate := range previous {
		if _, ok := current[id]; !ok {
			logger.Info("transaction id removed",
				"id", id,
				"booking_date", bookingDate,
				"hours_since_booking", hoursSinceBooking(bookingDate, now),
			)
		}
	}
}

// hoursSinceBooking returns the hours from midnight UTC on bookingDate to now,
// rounded to 0.1h. The writer compares the date-only booking date against
// now minus YNAB_DELAY, so this is the same reference point. An unparseable
// date returns -1.
func hoursSinceBooking(bookingDate string, now time.Time) float64 {
	day, err := time.Parse(dateFormat, bookingDate)
	if err != nil {
		return -1
	}
	hours := now.Sub(day).Hours()
	return math.Round(hours*10) / 10
}
