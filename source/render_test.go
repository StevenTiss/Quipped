package main

import (
	"context"
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func ffmpegFor(t *testing.T) string {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("needs FFmpeg")
	}
	return ff
}

func TestEdit(t *testing.T) {
	ff, dir := ffmpegFor(t), t.TempDir()
	run := func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command(ff, append([]string{"-v", "error", "-y"}, args...)...)
		var errs strings.Builder
		cmd.Stderr = &errs
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err, errs.String())
		}
		return out
	}
	// A solid colour and a tone of its own for each clip.
	clip := func(name, colour, size string, tone int) {
		run("-f", "lavfi", "-i", "color=c="+colour+":s="+size+":r=30:d=6", "-f", "lavfi", "-i", fmt.Sprintf("sine=f=%d:r=48000:d=6,volume=4", tone),
			"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", filepath.Join(dir, name))
	}
	clip("red.mp4", "0xff0000", "320x180", 400)
	clip("green.mp4", "0x00ff00", "320x180", 1000)
	clip("blue.mp4", "0x0000ff", "180x180", 2500)
	item := func(name string, track int, start, in, out float64) editItem {
		return editItem{Clip: name, file: filepath.Join(dir, name), Track: track, Start: start, In: in, Out: out, Opacity: 1}
	}
	a := item("red.mp4", 0, 0, 1, 3) // 0-2 s, alone
	b := item("green.mp4", 1, 1, 0, 4)
	b.FadeOut = 1                       // 1-5 s, hidden behind red until 2 s
	c := item("blue.mp4", 0, 3, 0.5, 5) // 3-7.5 s, half see-through, square
	c.Opacity, c.Gains = 0.5, map[int]float64{0: 0}
	d := item("red.mp4", 2, 8, 0, 1) // after a gap
	e := &Editor{}
	file, err := e.runEdit(context.Background(), ff, filepath.Join(dir, "out"), editRequest{Name: "x", Items: []editItem{a, b, c, d}})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(run("-i", file, "-vf", "scale=2:2,format=gray", "-f", "rawvideo", "-")) / 4; n != 270 {
		t.Fatal("frames:", n)
	}
	info := clipSound(context.Background(), ff, file)
	if info.Width != 320 || info.Height != 180 || math.Abs(info.Duration-9) > .05 {
		t.Fatalf("%+v", info)
	}
	pixel := func(at float64, x int) [3]int {
		p := run("-ss", fmt.Sprint(at), "-i", file, "-frames:v", "1", "-vf", fmt.Sprintf("crop=4:4:%d:88,scale=1:1,format=rgb24", x), "-f", "rawvideo", "-")
		return [3]int{int(p[0]), int(p[1]), int(p[2])}
	}
	for _, x := range []struct {
		at   float64
		x    int
		want [3]int
		what string
	}{
		{0.5, 160, [3]int{255, 0, 0}, "red alone"},
		{1.9, 160, [3]int{255, 0, 0}, "red hides green"},
		{2.1, 160, [3]int{0, 255, 0}, "green once red ends"},
		{3.5, 160, [3]int{0, 127, 127}, "blue half over green"},
		{3.5, 10, [3]int{0, 127, 0}, "blue's side bars over green"},
		{4.5, 160, [3]int{0, 64, 127}, "green half faded, behind blue"},
		{6, 160, [3]int{0, 0, 127}, "half blue over nothing"},
		{7.8, 160, [3]int{0, 0, 0}, "the gap"},
		{8.5, 160, [3]int{255, 0, 0}, "red at the end"},
	} {
		got := pixel(x.at, x.x)
		for i := range got {
			if d := got[i] - x.want[i]; d > 14 || d < -14 {
				t.Errorf("%s: %v, want %v", x.what, got, x.want)
				break
			}
		}
	}
	// Loudness of a tone in a short stretch.
	tone := func(at float64, f int) float64 {
		raw := run("-ss", fmt.Sprint(at), "-t", "0.2", "-i", file, "-map", "0:a:0", "-ac", "1", "-ar", "8000", "-f", "s16le", "-")
		var re, im float64
		n := len(raw) / 2
		for i := 0; i < n; i++ {
			v, w := float64(int16(uint16(raw[2*i])|uint16(raw[2*i+1])<<8)), 2*math.Pi*float64(f*i)/8000
			re, im = re+v*math.Cos(w), im+v*math.Sin(w)
		}
		return math.Hypot(re, im) / float64(n)
	}
	full := tone(0.4, 400)
	for _, x := range []struct {
		at   float64
		f    int
		want float64
	}{{1.5, 400, 1}, {1.5, 1000, 1}, {2.5, 400, 0}, {2.5, 1000, 1}, {4.4, 1000, .5}, {3.5, 2500, 0}, {7.7, 400, 0}, {8.3, 400, 1}} {
		if got := tone(x.at, x.f) / full; math.Abs(got-x.want) > .08 {
			t.Errorf("%d Hz at %.1f s: %.2f, want %.2f", x.f, x.at, got, x.want)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "out", ".saving-*")); len(left) > 0 {
		t.Error("left behind", left)
	}
}

// Cutting a clip and leaving the pieces where they are must change nothing.
func TestCutIsSeamless(t *testing.T) {
	ff, dir := ffmpegFor(t), t.TempDir()
	src := filepath.Join(dir, "a.mp4")
	// Every frame has its own brightness, and there's a clean tone.
	if out, err := exec.Command(ff, "-v", "error", "-f", "lavfi", "-i", "color=black:s=64x64:r=60:d=4,geq=lum='16+mod(N*37\\,200)':cb=128:cr=128", "-f", "lavfi", "-i", "sine=f=440:r=48000:d=4",
		"-c:v", "libx264", "-crf", "10", "-pix_fmt", "yuv420p", "-c:a", "aac", src).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	var items []editItem
	cuts := []float64{0, 0.5, 1.2345, 1.3, 2.71828, 3.9}
	for i := 0; i+1 < len(cuts); i++ {
		items = append(items, editItem{Clip: "a.mp4", file: src, Start: cuts[i], In: cuts[i], Out: cuts[i+1], Opacity: 1})
	}
	e := &Editor{}
	file, err := e.runEdit(context.Background(), ff, dir, editRequest{Items: items})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(file) != "a edited.mp4" {
		t.Error(file)
	}
	frames := func(f string) []byte {
		b, err := exec.Command(ff, "-v", "error", "-i", f, "-vf", "scale=1:1,format=gray", "-f", "rawvideo", "-").Output()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	was, is := frames(src), frames(file)
	if len(is) != 234 {
		t.Fatal(len(is), "frames")
	}
	for i := range is {
		if d := int(is[i]) - int(was[i]); d > 6 || d < -6 {
			t.Fatalf("frame %d: %d, was %d", i, is[i], was[i])
		}
	}
	pcm, _ := exec.Command(ff, "-v", "error", "-i", file, "-ac", "1", "-f", "s16le", "-").Output()
	worst, last := 0, 0
	for i := 2 * 2048; i+1 < len(pcm)-2*4096; i += 2 { // a click would be a sudden jump
		v := int(int16(uint16(pcm[i]) | uint16(pcm[i+1])<<8))
		if i > 2*2048 {
			worst = max(worst, max(v-last, last-v))
		}
		last = v
	}
	if worst > 500 { // the tone itself moves by about 240 a sample
		t.Error("click in the sound:", worst)
	}
}

func TestEditChecks(t *testing.T) {
	ok := editItem{Out: 1, Opacity: 1}
	bad := []editItem{{Out: 1, Opacity: 2}, {Out: 1, Track: 3}, {Out: 0}, {Out: math.NaN()}, {Out: 1, Start: -1}, {Out: 1, Start: 3600}, {Out: 1, FadeIn: -1}, {Out: 1, Gains: map[int]float64{0: 9}}}
	if err := (&editRequest{Items: []editItem{ok}}).check(); err != nil {
		t.Fatal(err)
	}
	for _, b := range bad {
		if (&editRequest{Items: []editItem{ok, b}}).check() == nil {
			t.Errorf("accepted %+v", b)
		}
	}
}
