package util

import (
	"testing"

	"github.com/stretchr/testify/assert"
	tb "gopkg.in/telebot.v3"
)

func TestUTF16Len(t *testing.T) {
	tests := []struct {
		name string
		text string
		want int
	}{
		{"empty", "", 0},
		{"ascii", "hello", 5},
		{"cjk is one unit each", "你好", 2},
		{"astral emoji is two units", "😀", 2},
		{"mixed", "a😀b", 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, UTF16Len(tt.text))
		})
	}
}

func TestFloodRetryAfterIgnoresOtherErrors(t *testing.T) {
	for _, err := range []error{nil, tb.ErrTooLongMessage, tb.ErrMessageNotModified} {
		wait, flooded := FloodRetryAfter(err)
		assert.False(t, flooded)
		assert.Zero(t, wait)
	}
}

func TestGetNameHandlesNilAndFormatsNames(t *testing.T) {
	assert.Equal(t, "", GetName(nil))
	assert.Equal(t, "Alice", GetName(&tb.User{FirstName: "Alice"}))
	assert.Equal(t, "Alice Smith", GetName(&tb.User{FirstName: "Alice", LastName: "Smith"}))
}
