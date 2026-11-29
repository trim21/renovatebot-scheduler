// Package types holds custom field types used by the ent schema.
package types

import (
	"database/sql/driver"
	"fmt"
	"time"
)

// UnixTime stores a timestamp as unix seconds. SQLite has no timezone-aware
// time type and orders text lexicographically, so formatted times would sort
// by wall clock instead of by instant; an integer column has neither problem.
type UnixTime time.Time

func (t UnixTime) Time() time.Time {
	return time.Time(t)
}

// Value stores the zero time as 0 so an unset field reads as 0 in the
// database instead of the year 1 in unix seconds.
func (t UnixTime) Value() (driver.Value, error) {
	if time.Time(t).IsZero() {
		return int64(0), nil
	}
	return time.Time(t).Unix(), nil
}

func (t *UnixTime) Scan(src any) error {
	switch value := src.(type) {
	case nil:
		*t = UnixTime{}
	case int64:
		if value == 0 {
			*t = UnixTime{}
			return nil
		}
		*t = UnixTime(time.Unix(value, 0).UTC())
	case int:
		*t = UnixTime(time.Unix(int64(value), 0).UTC())
	default:
		return fmt.Errorf("scan %T into UnixTime", src)
	}
	return nil
}
