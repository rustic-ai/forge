package app

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// DateLayout is how a Date is written: a calendar day, such as 2026-03-10.
const DateLayout = "2006-01-02"

// Date is a calendar day with no time or zone, such as an app's creation
// date. It reads a plain date or a timestamp at midnight UTC (YAML turns an
// unquoted 2026-03-10 into one) and is written as a plain date.
type Date struct{ time.Time }

// ParseDate reads a plain date (2026-03-10).
func ParseDate(text string) (Date, error) {
	t, err := time.Parse(DateLayout, strings.TrimSpace(text))
	if err != nil {
		return Date{}, fmt.Errorf("%q is not a date such as 2026-03-10", text)
	}
	return Date{t}, nil
}

func (d Date) String() string { return d.Format(DateLayout) }

func (d Date) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

func (d *Date) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return fmt.Errorf("a date must be a string such as 2026-03-10")
	}
	if parsed, err := ParseDate(text); err == nil {
		*d = parsed
		return nil
	}
	t, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return fmt.Errorf("%q is not a date such as 2026-03-10", text)
	}
	t = t.UTC()
	if t.Hour() != 0 || t.Minute() != 0 || t.Second() != 0 || t.Nanosecond() != 0 {
		return fmt.Errorf("%q has a time of day; write only the date, such as %s", text, t.Format(DateLayout))
	}
	*d = Date{time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)}
	return nil
}

// SourceDateEpoch is the variable that fixes a build's timestamps, for
// reproducible packages (https://reproducible-builds.org/specs/source-date-epoch/).
const SourceDateEpoch = "SOURCE_DATE_EPOCH"

// buildTime is the time pack stamps as a package's update time: the
// SOURCE_DATE_EPOCH in seconds when it is set, else now. Whole seconds, UTC.
func buildTime() (time.Time, error) {
	if raw := strings.TrimSpace(os.Getenv(SourceDateEpoch)); raw != "" {
		seconds, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || seconds < 0 {
			return time.Time{}, fmt.Errorf("%s must be whole seconds since 1970, not %q", SourceDateEpoch, raw)
		}
		return time.Unix(seconds, 0).UTC(), nil
	}
	return time.Now().UTC().Truncate(time.Second), nil
}
