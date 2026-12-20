package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// ffmpeg progress line, e.g.:
// frame= 5388 fps= 64 q=39.2 Lsize=    3767KiB time=00:03:00.50 bitrate= 170.9kbits/s speed=2.16x elapsed=0:01:23.75
// Lines with time=N/A (mid-encode on some builds) intentionally do not match and are skipped.
// Size unit may be kB (ffmpeg <= 7.0) or KiB (>= 7.1); both are accepted.
var progressRe = regexp.MustCompile(`^frame=\s*(\d+)\s+fps=\s*([\d.]+)\s+q=\s*([+-]?[\d.]+)\s+L?size=\s*([\d.]+)(?:kB|KiB|MiB)?\s+time=\s*(\d+:\d+:\d+\.\d+)\s+bitrate=\s*([\d.]+)kbits/s(?:\s+dup=\s*(\d+))?(?:\s+drop=\s*(\d+))?\s+speed=\s*([\d.]+)x`)

type progressEvent struct {
	Frame   int64
	FPS     float64
	Size    float64
	TimeSec float64
	Bitrate float64
	Drop    int64
	Speed   float64
}

func parseProgressLine(line string) (*progressEvent, bool) {
	m := progressRe.FindStringSubmatch(strings.TrimSpace(line))
	if m == nil {
		return nil, false
	}
	ev := &progressEvent{}
	ev.Frame, _ = strconv.ParseInt(m[1], 10, 64)
	ev.FPS, _ = strconv.ParseFloat(m[2], 64)
	ev.Size, _ = strconv.ParseFloat(m[4], 64)
	ev.TimeSec = parseClock(m[5])
	ev.Bitrate, _ = strconv.ParseFloat(m[6], 64)
	if m[8] != "" {
		ev.Drop, _ = strconv.ParseInt(m[8], 10, 64)
	}
	ev.Speed, _ = strconv.ParseFloat(m[9], 64)
	return ev, true
}

func parseClock(s string) float64 {
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return 0
	}
	h, _ := strconv.ParseFloat(parts[0], 64)
	mi, _ := strconv.ParseFloat(parts[1], 64)
	se, _ := strconv.ParseFloat(parts[2], 64)
	return h*3600 + mi*60 + se
}

func formatClock(sec float64) string {
	h := int(sec) / 3600
	mi := (int(sec) % 3600) / 60
	se := sec - float64(h*3600+mi*60)
	return fmt.Sprintf("%02d:%02d:%05.2f", h, mi, se)
}

// progressEmitter writes EPGStation progress JSON lines to stdout.
// Percent is monotonic so reconnects/replays never move the UI backwards.
type progressEmitter struct {
	mu       sync.Mutex
	duration float64
	last     float64
	w        io.Writer
}

func newProgressEmitter(duration float64) *progressEmitter {
	return &progressEmitter{duration: duration, w: os.Stdout}
}

func (e *progressEmitter) emit(ev *progressEvent) {
	if e.duration <= 0 {
		return
	}
	pct := ev.TimeSec / e.duration
	if pct > 1 {
		pct = 1
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if pct < e.last {
		pct = e.last
	}
	e.last = pct
	log := fmt.Sprintf("frame= %d fps=%v size=%v time=%s bitrate=%v drop=%d speed=%v",
		ev.Frame, trimFloat(ev.FPS), trimFloat(ev.Size), formatClock(ev.TimeSec), trimFloat(ev.Bitrate), ev.Drop, trimFloat(ev.Speed))
	out, _ := json.Marshal(map[string]any{"type": "progress", "percent": pct, "log": log})
	fmt.Fprintln(e.w, string(out))
}

func trimFloat(f float64) string {
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// scanProgress reads r, splitting on \r and \n (ffmpeg updates progress with \r),
// and emits every parseable progress line. Returns when r is exhausted.
func scanProgress(r io.Reader, em *progressEmitter) {
	scanProgressTail(r, em, 0)
}

// scanProgressTail is scanProgress plus retention of the last tailN
// non-progress lines, so a failing local ffmpeg can be diagnosed.
func scanProgressTail(r io.Reader, em *progressEmitter, tailN int) []string {
	br := bufio.NewReader(r)
	var buf []byte
	var tail []string
	one := make([]byte, 1)
	flush := func() {
		if len(buf) == 0 {
			return
		}
		if ev, ok := parseProgressLine(string(buf)); ok {
			em.emit(ev)
		} else if tailN > 0 {
			tail = append(tail, string(buf))
			if len(tail) > tailN {
				tail = tail[len(tail)-tailN:]
			}
		}
		buf = buf[:0]
	}
	for {
		n, err := br.Read(one)
		if n > 0 {
			c := one[0]
			if c == '\r' || c == '\n' {
				flush()
			} else {
				buf = append(buf, c)
				if len(buf) > 8192 { // safety: drop pathological lines
					buf = buf[:0]
				}
			}
		}
		if err != nil {
			flush()
			return tail
		}
	}
}
