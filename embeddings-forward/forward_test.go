package main

import (
	"testing"
	"time"
)

func TestRetryAfter(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		value string
		want  time.Duration
	}{
		{name: "ordinary", value: " 120 ", want: 2 * time.Minute},
		{name: "above cap", value: "3601", want: time.Hour},
		{name: "would overflow duration", value: "9223372036854775807", want: time.Hour},
		{name: "negative", value: "-5"},
		{name: "invalid", value: "later"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			headers := map[string][]string{"retry-after": {tc.value}}
			if got := retryAfter(headers); got != tc.want {
				t.Fatalf("retryAfter(%q) = %s, want %s", tc.value, got, tc.want)
			}
		})
	}
}
