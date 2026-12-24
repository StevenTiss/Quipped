package main

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"
)

func TestGPULoad(t *testing.T) {
	load, by := gpuLoad([]gpuSample{
		{"pid_10_luid_0x0_0x1_phys_0_eng_3_engtype_VideoEncode", 60},
		{"pid_11_luid_0x0_0x1_phys_0_eng_3_engtype_VideoEncode", 20}, // same engine: adds up
		{"pid_10_luid_0x0_0x1_phys_0_eng_0_engtype_3D", 4},
		{"pid_10_luid_0x0_0x1_phys_0_eng_9_engtype_Compute_0", 2},
		{"pid_10_luid_0x0_0x2_phys_0_eng_0_engtype_3D", 50}, // the other card
		{"pid_99_luid_0x0_0x1_phys_0_eng_0_engtype_3D", 95}, // the game, not us
		{"_Total", 50},
	}, map[int]bool{10: true, 11: true})
	if load != 6 || by["VideoEncode"] != 80 || by["3D"] != 4 {
		t.Fatal(load, by)
	}
	var u Usage
	if u.adjust(40, 500, 2000); u.GPU != 10 || u.Raw != 40 {
		t.Fatal(u)
	}
	if u = (Usage{}); true {
		u.adjust(40, 0, 0)
	}
	if u.GPU != 40 || u.Clock != 0 {
		t.Fatal(u)
	}
}

func TestRateMeter(t *testing.T) {
	var m rateMeter
	if m.line("[h264_nvenc @ 0x1] error=3", 0) || m.line("Error opening output", 0) {
		t.Fatal("swallowed an error message")
	}
	for i := 0; i <= 10; i++ { // 60 out per second, 15 of them repeats
		for _, l := range []string{fmt.Sprintf("frame=%d", i*60), "stream_0_0_q=2.0", fmt.Sprintf("dup_frames=%d", i*15), "progress=continue"} {
			if !m.line(l, float64(i)) {
				t.Fatal(l)
			}
		}
	}
	if r := m.perSecond(10, 60); r != 45 {
		t.Fatal(r)
	}
	if r := m.perSecond(20, 60); r != -1 {
		t.Fatal("stale", r)
	}
}

// The real FFmpeg: a source that only manages 20 fps, recorded at 60.
func TestRateFromFFmpeg(t *testing.T) {
	var m rateMeter
	var errs tailWriter
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-progress", "pipe:2", "-stats_period", "1",
		"-f", "lavfi", "-i", "testsrc2=s=160x90:r=20:d=8,realtime", "-r", "60", "-f", "null", "-")
	cmd.Stderr = &progressFilter{meter: &m, errs: &errs}
	if err := cmd.Run(); err != nil || strings.TrimSpace(errs.String()) != "" {
		t.Fatal(err, errs.String())
	}
	if r := m.perSecond(now(), 60); r < 17 || r > 23 {
		t.Fatal(r)
	}
}

func TestResting(t *testing.T) {
	desktop, game := gpuClocks{1950, 3180, 810, 10501}, gpuClocks{2790, 3180, 10251, 10501}
	hot := gpuClocks{2000, 3180, 10251, 10501}
	var m restMeter
	for i, s := range []struct {
		c      gpuClocks
		others float64
		want   bool
	}{
		{desktop, 5, false}, {desktop, 5, true}, // settles after two readings
		{game, 90, true}, {desktop, 5, true}, // one stray reading is ignored
		{game, 90, true}, {game, 90, false},
		{hot, 97, false}, {hot, 97, false}, // slowed by heat, but a game is running
		{gpuClocks{}, 0, false}, {gpuClocks{}, 0, false}, // no NVIDIA driver
	} {
		if got := m.update(s.c, s.others); got != s.want {
			t.Fatal(i, got)
		}
	}
}
