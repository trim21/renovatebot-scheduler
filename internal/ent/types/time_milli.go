package types

import (
	"database/sql/driver"
	"fmt"
	"time"
)

// UnixMilli stores a timestamp as unix milliseconds. The queue uses it because
// its due times are compared against a debounce window, which needs sub-second
// precision; run history keeps the coarser UnixTime.
type UnixMilli time.Time

func (t UnixMilli) Time() time.Time {
	return time.Time(t)
}

func (t UnixMilli) Value() (driver.Value, error) {
	if time.Time(t).IsZero() {
		return int64(0), nil
	}
	return time.Time(t).UnixMilli(), nil
}

func (t *UnixMilli) Scan(src any) error {
	switch value := src.(type) {
	case nil:
		*t = UnixMilli{}
	case int64:
		if value == 0 {
			*t = UnixMilli{}
			return nil
		}
		*t = UnixMilli(time.UnixMilli(value).UTC())
	case int:
		*t = UnixMilli(time.UnixMilli(int64(value)).UTC())
	default:
		return fmt.Errorf("scan %T into UnixMilli", src)
	}
	return nil
}
