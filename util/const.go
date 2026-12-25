package util

import "time"

var (
	// TimeZoneCST China Standard time zone.
	TimeZoneCST = loadLocationOrFixed("Asia/Shanghai", "CST", 8*60*60)
	// TimeFormat time format.
	TimeFormat = "2006/01/02-15:04:05"
)

func loadLocationOrFixed(name, fallbackName string, fallbackOffset int) *time.Location {
	if loc, err := time.LoadLocation(name); err == nil && loc != nil {
		return loc
	}
	return time.FixedZone(fallbackName, fallbackOffset)
}
