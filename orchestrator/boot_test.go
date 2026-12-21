package main

import "testing"

func TestBootVolumeGB(t *testing.T) {
	const gib = 1024 * 1024 * 1024
	cases := []struct {
		input   int64
		want    int64
		wantErr bool
	}{
		{1 * gib, 50, false},  // small input: floor
		{27 * gib, 50, false}, // M-1 class: 27*1.3+10 = 45.1 -> floor
		{31 * gib, 51, false}, // just over the floor
		{40 * gib, 62, false}, // 40*1.3+10 = 62
		{400 * gib, 0, true},  // over the 500GB cap
	}
	for _, tc := range cases {
		got, err := bootVolumeGB(tc.input, 50, 500)
		if tc.wantErr {
			if err == nil {
				t.Errorf("input %d: want error, got %d", tc.input, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("input %d: got %d, %v; want %d", tc.input, got, err, tc.want)
		}
	}
}
