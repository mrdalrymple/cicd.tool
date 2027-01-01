package localdata

import (
	"fmt"
	"time"
)

// storedTime is a time as the database holds it: milliseconds since 1970 in
// UTC, which sort and compare the same in every database, or 0 for none.
func storedTime(value time.Time) int64 {
	if value.IsZero() {
		return 0
	}
	return value.UnixMilli()
}

// readTime scans a stored time into a variable; 0 becomes the zero time.
func readTime(into *time.Time) timeReader { return timeReader{into} }

type timeReader struct{ into *time.Time }

func (r timeReader) Scan(value any) error {
	stored, ok := value.(int64)
	if !ok {
		return fmt.Errorf("a stored time is %T, not a whole number", value)
	}
	*r.into = time.Time{}
	if stored != 0 {
		*r.into = time.UnixMilli(stored).UTC()
	}
	return nil
}
