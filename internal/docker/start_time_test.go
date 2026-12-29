package docker

import (
	"testing"
	"time"
)

func TestParseContainerStartTime(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		wantZero bool
	}{
		{name: "empty", raw: "", wantZero: true},
		{name: "docker zero sentinel", raw: "0001-01-01T00:00:00Z", wantZero: true},
		{name: "invalid timestamp", raw: "not-a-date", wantZero: true},
		{name: "valid rfc3339nano", raw: "2026-12-27T13:12:04.123456789Z", wantZero: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseContainerStartTime(tc.raw)
			if got.IsZero() != tc.wantZero {
				t.Fatalf("parseContainerStartTime(%q).IsZero() = %v, want %v", tc.raw, got.IsZero(), tc.wantZero)
			}
			if !tc.wantZero {
				want := time.Date(2026, 12, 27, 13, 12, 4, 123456789, time.UTC)
				if !got.Equal(want) {
					t.Fatalf("parseContainerStartTime(%q) = %v, want %v", tc.raw, got, want)
				}
			}
		})
	}
}
