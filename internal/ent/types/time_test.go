package types

import (
	"testing"
	"time"
)

func TestUnixTimeRoundTrip(t *testing.T) {
	at := time.Date(2026, 11, 30, 12, 34, 56, 0, time.FixedZone("CST", 8*3600))
	value, err := UnixTime(at).Value()
	if err != nil {
		t.Fatal(err)
	}
	if value != at.Unix() {
		t.Fatalf("expected unix seconds %d, got %v", at.Unix(), value)
	}

	var scanned UnixTime
	if err := scanned.Scan(value); err != nil {
		t.Fatal(err)
	}
	if !scanned.Time().Equal(at) {
		t.Fatalf("expected %v, got %v", at, scanned.Time())
	}
}

func TestUnixTimeZeroValue(t *testing.T) {
	value, err := UnixTime{}.Value()
	if err != nil {
		t.Fatal(err)
	}
	if value != int64(0) {
		t.Fatalf("expected 0 for the zero time, got %v", value)
	}

	var scanned UnixTime
	if err := scanned.Scan(value); err != nil {
		t.Fatal(err)
	}
	if !scanned.Time().IsZero() {
		t.Fatalf("expected the zero time, got %v", scanned.Time())
	}
}
