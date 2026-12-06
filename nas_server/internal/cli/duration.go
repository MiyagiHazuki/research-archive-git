package cli

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// humanDuration renders a length of time for a reader as one catalog value,
// cli.time.duration: its whole hours and minutes, its seconds as a decimal
// when a fraction of a second is present, a flag for each component that is
// present and one for zero, so the template of each language owns the unit
// words and decides which components appear. The rendered value is trimmed,
// so a template may end each component that another can follow with its
// separator. A negative time, such as an elapsed time whose end precedes its
// start, reads as zero. Machine reports keep the Go duration string, and flag
// defaults and settings keep the syntax they accept.
func (c *cli) humanDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	secs := d % time.Minute
	seconds := strconv.FormatInt(int64(secs/time.Second), 10)
	if frac := secs % time.Second; frac != 0 {
		seconds += "." + strings.TrimRight(fmt.Sprintf("%09d", frac), "0")
	}
	return strings.TrimSpace(c.t("cli.time.duration",
		"hours", int64(d/time.Hour), "has_hours", d >= time.Hour,
		"minutes", int64(d%time.Hour/time.Minute), "has_minutes", d%time.Hour >= time.Minute,
		"seconds", seconds, "has_seconds", secs != 0,
		"zero", d == 0))
}

// durationText is the elapsed time of a job in nanoseconds, rounded to the
// nearest second as it has always been shown.
func (c *cli) durationText(ns int64) string {
	return c.humanDuration(time.Duration(ns).Round(time.Second))
}
