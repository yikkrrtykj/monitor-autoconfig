// Package timefmt is the single representation of stored and served times
// (R-08): UTC, RFC 3339, with exactly nine fractional digits. Every value
// has the same length, so text order (SQL comparisons, ORDER BY, CHECK
// constraints) is time order. Trimmed RFC3339Nano is not: "10:00:00.5Z"
// sorts before "10:00:00Z".
package timefmt

import "time"

// Layout is the fixed-width storage layout.
const Layout = "2006-01-02T15:04:05.000000000Z"

// Format renders t in UTC with nine fractional digits.
func Format(t time.Time) string { return t.UTC().Format(Layout) }

// Parse reads any RFC 3339 time, including the trimmed form written before
// schema 5.
func Parse(s string) (time.Time, error) { return time.Parse(time.RFC3339Nano, s) }
