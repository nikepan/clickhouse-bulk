package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseByteSize(t *testing.T) {
	ok := map[string]int64{
		"1":      1,
		"512B":   512,
		"1K":     1000,
		"1kb":    1000,
		"1KiB":   1024,
		"1Ki":    1024,
		"100M":   100_000_000,
		"100MiB": 100 << 20,
		"1.5G":   1_500_000_000,
		" 2 M ":  2_000_000,
		"1GiB":   1 << 30,
	}
	for in, want := range ok {
		got, err := ParseByteSize(in)
		assert.Nil(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"", "abc", "-1M", "0", "1X", "1 MBB", "100EiB"} {
		_, err := ParseByteSize(in)
		assert.NotNil(t, err, in)
	}
}
