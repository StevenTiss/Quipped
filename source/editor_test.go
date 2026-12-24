package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestCleanName(t *testing.T) {
	for in, want := range map[string]string{
		`a<b>:c?.mp4`: "abc", `..\..\evil`: "evil", "  . ": "", "NUL": "NUL clip", "Best win!": "Best win!",
	} {
		if got := cleanName(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

// Set QUIPPED_EDIT to a folder of clips to try the editor page by hand.
func TestServeEditor(t *testing.T) {
	dir := os.Getenv("QUIPPED_EDIT")
	if dir == "" {
		t.Skip()
	}
	ff, _ := exec.LookPath("ffmpeg")
	c := defaultConfig()
	c.OutputFolder = dir
	c.TrimFolder = dir + "/Output"
	e := Editor{settings: func() (Config, string) { return c, ff }, reveal: func(f string) { os.WriteFile(dir+"/revealed", []byte(f), 0o644) }}
	rate, clock := 60.0, 450
	on, info := true, map[string]any{"saveCount": 0, "saved": "", "saveError": "", "updating": "", "updateError": "", "updated": false}
	e.state = func() any {
		clock += 15 // so the figures change while they are being read
		m := map[string]any{"on": on, "status": "Buffering last 2 min · NVIDIA (GPU)", "hotkeyOK": true, "canUpdate": os.Getenv("QUIPPED_RELEASE") == "", "newVersion": os.Getenv("QUIPPED_RELEASE"), "startup": true, "displays": 2, "splitProblem": os.Getenv("QUIPPED_SPLIT"), "usage": Usage{512, 2.1, 9.8, clock, 2100, map[string]float64{"VideoEncode": 81, "3D": 9.8}, clock > 600 && clock < 700}, "rate": rate, "config": c}
		for k, v := range info {
			m[k] = v
		}
		return m
	}
	e.do = func(a string, b []byte) (any, error) {
		switch a {
		case "toggle":
			on = !on
			rate = 41.3
		case "browse":
			return `D:\Clips`, nil
		case "mics":
			return []map[string]string{{"id": "a", "name": "Microphone (HyperX QuadCast S USB Microphone)"}, {"id": "b", "name": "Headset (WH-1000XM5)"}}, nil
		case "settings":
			os.WriteFile(dir+"/settings", b, 0o644)
			return true, json.Unmarshal(b, &c)
		case "save":
			info["saveCount"], info["saved"] = info["saveCount"].(int)+1, os.Getenv("QUIPPED_NEW")
		case "update":
			info["updating"] = "Building the update…"
			time.AfterFunc(3*time.Second, func() { info["updating"], info["updateError"] = "", "# quipped\nundefined: thing" })
		case "closed":
			os.WriteFile(dir+"/closed", b, 0o644)
		case "dismiss":
			info["updateError"] = ""
		}
		return true, nil
	}
	u, err := e.url()
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(dir+"/url", []byte(u), 0o644)
	time.Sleep(150 * time.Second)
}

func TestClipSound(t *testing.T) {
	a := parseSound(`Input #0, mov,mp4, from 'x':
  Stream #0:0[0x1](und): Video: h264 (High) (avc1 / 0x31637661), 60 fps (default)
    Metadata:
      handler_name    : VideoHandler
  Stream #0:1[0x2](und): Audio: aac (LC), 48000 Hz, stereo (default)
      Metadata:
        handler_name    : All sound
  Stream #0:2[0x3](und): Audio: aac (LC), 48000 Hz, stereo
      Metadata:
        handler_name    : Discord
`)
	if !a.Mixed || len(a.Tracks) != 1 || a.Tracks[0] != (clipTrack{1, "Discord"}) {
		t.Fatal(a)
	}
}
