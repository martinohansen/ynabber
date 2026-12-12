package enablebanking

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func churnTestLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

func TestIDChurnTrackerLogsAppearedAndRemoved(t *testing.T) {
	var buf bytes.Buffer
	logger := churnTestLogger(&buf)
	tracker := newIDChurnTracker()
	day1 := time.Date(2026, 12, 12, 0, 31, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 12, 8, 31, 0, 0, time.UTC)

	tracker.observe(logger, "acc-1", map[string]string{"synth:aaa": "2026-12-11", "synth:bbb": "2026-12-11"}, day1)
	if buf.Len() != 0 {
		t.Fatalf("first fetch logged %q, want nothing", buf.String())
	}

	tracker.observe(logger, "acc-1", map[string]string{"synth:aaa": "2026-12-11", "synth:ccc": "2026-12-11"}, day2)
	out := buf.String()
	if !strings.Contains(out, `msg="transaction id appeared" id=synth:ccc booking_date=2026-12-11 hours_since_booking=32.5`) {
		t.Errorf("missing appeared line in %q", out)
	}
	if !strings.Contains(out, `msg="transaction id removed" id=synth:bbb booking_date=2026-12-11 hours_since_booking=32.5`) {
		t.Errorf("missing removed line in %q", out)
	}
	if strings.Contains(out, "synth:aaa") {
		t.Errorf("unchanged ID logged in %q", out)
	}
}

func TestIDChurnTrackerKeepsAccountsSeparate(t *testing.T) {
	var buf bytes.Buffer
	logger := churnTestLogger(&buf)
	tracker := newIDChurnTracker()
	now := time.Date(2026, 12, 12, 8, 31, 0, 0, time.UTC)

	tracker.observe(logger, "acc-1", map[string]string{"synth:aaa": "2026-12-11"}, now)
	tracker.observe(logger, "acc-2", map[string]string{"synth:bbb": "2026-12-11"}, now)
	if buf.Len() != 0 {
		t.Fatalf("first fetch per account logged %q, want nothing", buf.String())
	}
}

func TestIDChurnTrackerNilIsNoOp(t *testing.T) {
	var buf bytes.Buffer
	var tracker *idChurnTracker
	tracker.observe(churnTestLogger(&buf), "acc-1", map[string]string{"synth:aaa": "2026-12-11"}, time.Now())
	if buf.Len() != 0 {
		t.Errorf("nil tracker logged %q", buf.String())
	}
}

func TestHoursSinceBooking(t *testing.T) {
	now := time.Date(2026, 12, 12, 8, 31, 0, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		bookingDate string
		want        float64
	}{
		{name: "one day and a half", bookingDate: "2026-12-11", want: 32.5},
		{name: "same day", bookingDate: "2026-12-12", want: 8.5},
		{name: "unparseable", bookingDate: "not-a-date", want: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hoursSinceBooking(tc.bookingDate, now); got != tc.want {
				t.Errorf("hoursSinceBooking(%q) = %v, want %v", tc.bookingDate, got, tc.want)
			}
		})
	}
}

// TestFetchSessionTransactionsLogsIDChurn checks that the fetch loop feeds the
// tracker: an entry_reference that changes between two fetches must show up as
// one appeared and one removed line.
func TestFetchSessionTransactionsLogsIDChurn(t *testing.T) {
	entryRef := "tx-first"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/accounts/account-1/transactions" {
			t.Errorf("unexpected request path %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{
			"transactions": [{
				"entry_reference": %q,
				"booking_date": "2026-12-11",
				"credit_debit_indicator": "DBIT",
				"status": "BOOK",
				"transaction_amount": {"currency": "NOK", "amount": "100.00"},
				"remittance_information": ["Test payment"]
			}],
			"pending": []
		}`, entryRef)
	}))
	defer server.Close()

	reader := newBulkTestReader(t, server, []AccountInfo{
		{UID: "account-1", AccountID: AccountID{IBAN: "NO9812345678901"}},
	})
	var buf bytes.Buffer
	reader.logger = churnTestLogger(&buf)
	reader.churn = newIDChurnTracker()

	ctx := context.Background()
	session, err := reader.Auth.Session(ctx)
	if err != nil {
		t.Fatalf("Session() error = %v", err)
	}
	if _, err := reader.fetchSessionTransactions(ctx, session); err != nil {
		t.Fatalf("first fetch error = %v", err)
	}
	if strings.Contains(buf.String(), "transaction id") {
		t.Fatalf("first fetch logged churn: %q", buf.String())
	}

	entryRef = "tx-second"
	if _, err := reader.fetchSessionTransactions(ctx, session); err != nil {
		t.Fatalf("second fetch error = %v", err)
	}
	out := buf.String()
	if !hasLogLine(out, `msg="transaction id appeared"`, "id=tx-second") {
		t.Errorf("missing appeared line in %q", out)
	}
	if !hasLogLine(out, `msg="transaction id removed"`, "id=tx-first") {
		t.Errorf("missing removed line in %q", out)
	}
}

// hasLogLine reports whether some line of out contains both fragments.
func hasLogLine(out string, fragments ...string) bool {
	for _, line := range strings.Split(out, "\n") {
		matched := true
		for _, f := range fragments {
			if !strings.Contains(line, f) {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}
