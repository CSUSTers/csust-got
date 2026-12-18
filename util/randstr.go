package util

import "math/rand/v2"

const (
	randChars            = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ1234567890"
	defaultRandStrLength = 8
)

// RandBytes returns random alphanumeric bytes of default length.
func RandBytes() []byte {
	buf := make([]byte, defaultRandStrLength)
	for i := range buf {
		buf[i] = randChars[rand.IntN(len(randChars))]
	}
	return buf
}
