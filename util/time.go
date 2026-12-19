package util

import (
	"math"
	"time"
)

// EvalDuration parses a Go duration string such as "2h11m" using time.ParseDuration.
func EvalDuration(s string) (time.Duration, error) {
	return time.ParseDuration(s)
}

// GetBanCD evaluate cd with ban time
// cd = 0.8x^2/log(x) + 50x.
func GetBanCD(d time.Duration) time.Duration {
	sec := d.Seconds()
	if sec <= 0 {
		return 0
	}
	var cd float64
	if sec < 2 {
		cd = 50 * sec
	} else {
		cd = 0.8*sec*sec/math.Log10(sec) + 50*sec
	}
	maxSec := float64(math.MaxInt64 / int64(time.Second))
	if math.IsNaN(cd) || math.IsInf(cd, 0) || cd >= maxSec {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(int64(cd)) * time.Second
}
