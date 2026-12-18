package config

import (
	"math"
	"time"
)

const (
	defaultModelRetryNums            = 3
	defaultModelRetryInitialInterval = 500 * time.Millisecond
	defaultModelStreamIdleTimeout    = 60 * time.Second
)

// Model is the model configuration for chat
type Model struct {
	Name                 string `mapstructure:"name"`
	BaseUrl              string `mapstructure:"base_url"`
	ApiKey               string `mapstructure:"api_key"`
	PromptLimit          int    `mapstructure:"prompt_limit"`
	Model                string `mapstructure:"model"`
	RetryNums            int    `mapstructure:"retry_nums"`
	RetryInterval        int    `mapstructure:"retry_interval"`
	RetryInitialInterval string `mapstructure:"retry_initial_interval"`
	Proxy                string `mapstructure:"proxy"`
	RequestTimeout       string `mapstructure:"request_timeout"`
	StreamIdleTimeout    string `mapstructure:"stream_idle_timeout"`

	Features ModelFeatures `mapstructure:"features"`
}

// ModelFeatures is the model features switch
type ModelFeatures struct {
	Image          bool `mapstructure:"image"`
	ImageBase64Raw bool `mapstructure:"image_base64_raw"` // send raw base64 instead of data URI
}

// RetryCount returns how many extra model-generation attempts are allowed after the first failure.
func (m *Model) RetryCount() int {
	if m == nil || m.RetryNums <= 0 {
		return defaultModelRetryNums
	}
	return m.RetryNums
}

// RetryInitialDelay returns the first exponential-backoff delay for retryable model errors.
func (m *Model) RetryInitialDelay() time.Duration {
	if m == nil {
		return defaultModelRetryInitialInterval
	}
	if d := parseFlexibleDuration(m.RetryInitialInterval, 0); d > 0 {
		return d
	}
	if m.RetryInterval > 0 {
		return time.Duration(m.RetryInterval) * time.Second
	}
	return defaultModelRetryInitialInterval
}

// RequestTimeoutDuration returns the per-HTTP-request timeout for model calls; 0 disables it.
func (m *Model) RequestTimeoutDuration() time.Duration {
	if m == nil {
		return 0
	}
	return max(parseFlexibleDuration(m.RequestTimeout, 0), 0)
}

// StreamIdleTimeoutDuration returns how long a model stream may stay silent before it is retried; 0 disables the watchdog.
func (m *Model) StreamIdleTimeoutDuration() time.Duration {
	if m == nil {
		return defaultModelStreamIdleTimeout
	}
	d := parseFlexibleDuration(m.StreamIdleTimeout, defaultModelStreamIdleTimeout)
	if d < 0 {
		return defaultModelStreamIdleTimeout
	}
	return d
}

// FeatureSetting is the switch and setting for model features
type FeatureSetting struct {
	Image              bool `mapstructure:"image"`
	ImageResizeSetting struct {
		MaxWidth     int  `mapstructure:"max_width"`
		MaxHeight    int  `mapstructure:"max_height"`
		NotKeepRatio bool `mapstructure:"not_keep_ratio"`
	} `mapstructure:"image_resize"`
}

// ImageResize return the resized width and height for image
func (f *FeatureSetting) ImageResize(w, h int) (int, int) {
	mw, mh := f.ImageResizeSetting.MaxWidth, f.ImageResizeSetting.MaxHeight
	if mw <= 0 {
		mw = 512
	}
	if mh <= 0 {
		mh = 512
	}

	if f.ImageResizeSetting.NotKeepRatio {
		if w > mw {
			w = mw
		}
		if h > mh {
			h = mh
		}
	} else {
		ratio := float64(w) / float64(h)

		wOversize := float64(w) / float64(mw)
		hOversize := float64(h) / float64(mh)
		if wOversize > 1. || hOversize > 1. {
			if wOversize > hOversize {
				w = mw
				h = int(math.Round(float64(mw) / ratio))
			} else {
				h = mh
				w = int(math.Round(float64(mh) * ratio))
			}
		}
	}
	return w, h
}
