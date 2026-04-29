package land

import (
	"testing"
	"time"
)

func TestIsDuringWinterHoliday(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		t    time.Time
		want bool
	}{
		{
			name: "Dec 18 just before",
			t:    time.Date(2024, time.December, 18, 12, 0, 0, 0, time.UTC),
			want: false,
		},
		{
			name: "Dec 19 first day",
			t:    time.Date(2024, time.December, 19, 0, 0, 0, 0, time.UTC),
			want: true,
		},
		{
			name: "Dec 25 Christmas",
			t:    time.Date(2024, time.December, 25, 12, 0, 0, 0, time.UTC),
			want: true,
		},
		{
			name: "Jan 1 New Year",
			t:    time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC),
			want: true,
		},
		{
			name: "Jan 5 last day",
			t:    time.Date(2025, time.January, 5, 23, 59, 59, 0, time.UTC),
			want: true,
		},
		{
			name: "Jan 6 just after",
			t:    time.Date(2025, time.January, 6, 0, 0, 0, 0, time.UTC),
			want: false,
		},
		{
			name: "Jul 4 middle of summer",
			t:    time.Date(2024, time.July, 4, 12, 0, 0, 0, time.UTC),
			want: false,
		},
		{
			name: "Dec 31 23:59:59",
			t:    time.Date(2024, time.December, 31, 23, 59, 59, 0, time.UTC),
			want: true,
		},
		{
			name: "Jan 1 00:00:01",
			t:    time.Date(2025, time.January, 1, 0, 0, 1, 0, time.UTC),
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := isDuringWinterHoliday(tt.t)
			if got != tt.want {
				t.Errorf("isDuringWinterHoliday(%v) = %v, want %v", tt.t, got, tt.want)
			}
		})
	}
}
