package views

import (
	"testing"
	"time"
)

// Replays are listed like a broadcast rundown, with their length as a
// timecode: hours, minutes and seconds, each two digits.
func TestTimecode(t *testing.T) {
	cases := map[time.Duration]string{
		0:                                     "00:00:00",
		59*time.Second + 600*time.Millisecond: "00:00:59",
		84*time.Minute + 7*time.Second:        "01:24:07",
		26*time.Hour + 3*time.Minute:          "26:03:00",
		-5 * time.Second:                      "00:00:00",
	}
	for d, want := range cases {
		if got := timecode(d); got != want {
			t.Errorf("timecode(%v) = %q, want %q", d, got, want)
		}
	}
}
