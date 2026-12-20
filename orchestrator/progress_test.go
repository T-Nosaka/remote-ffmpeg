package main

import "testing"

func TestParseProgressLine(t *testing.T) {
	cases := []struct {
		line string
		ok   bool
		time float64
	}{
		// ffmpeg >= 7.1 KiB notation (observed on the worker image, 2026-12-11)
		{"frame= 5388 fps= 64 q=39.2 Lsize=    3767KiB time=00:03:00.50 bitrate= 170.9kbits/s speed=2.16x elapsed=0:01:23.75", true, 180.5},
		// mid-encode N/A line must be skipped
		{"frame= 5374 fps= 64 q=39.8 size=    3328KiB time=N/A bitrate=N/A speed=N/A elapsed=0:01:23.58", false, 0},
		// legacy kB notation with dup/drop fields
		{"frame=  900 fps= 52 q=39.2 Lsize=    8657kB time=00:00:30.02 bitrate=2362.0kbits/s dup=2 drop=0 speed=1.74x", true, 30.02},
		{"encoded 900 frames in 17.23s (52.25 fps), 2289.02 kb/s, Avg QP:37.77", false, 0},
		{"", false, 0},
	}
	for _, tc := range cases {
		ev, ok := parseProgressLine(tc.line)
		if ok != tc.ok {
			t.Errorf("line %q: ok=%v, want %v", tc.line, ok, tc.ok)
			continue
		}
		if ok && ev.TimeSec != tc.time {
			t.Errorf("line %q: time=%v, want %v", tc.line, ev.TimeSec, tc.time)
		}
	}
}

func TestSubstituteArgs(t *testing.T) {
	job := &Job{FFmpegArgs: []string{"-y", "-i", "{INPUT}", "-c:v", "libx265", "{OUTPUT}"}}
	got := substituteArgs(job, "/in/a.ts", "/out/b.mp4")
	want := []string{"-y", "-i", "/in/a.ts", "-c:v", "libx265", "/out/b.mp4"}
	if len(got) != len(want) {
		t.Fatalf("len=%d want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("arg %d: %q want %q", i, got[i], want[i])
		}
	}
}
