package main

import (
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestReplaySaveAndSync(t *testing.T) {
	c := defaultConfig()
	c.BufferSeconds, c.FPS, c.BitrateMbps, c.OutputFolder = 8, 60, 2, t.TempDir()
	c.Microphone = true
	ff, _ := exec.LookPath("ffmpeg")
	e := &Engine{cfg: c, ffmpeg: ff, status: func(s string) { t.Log(s) }}
	// Only the CPU encoder exists here, and there is no GPU surface to download.
	e.start2(t)
	time.Sleep(14 * time.Second)
	f, err := e.save(nil)
	e.stop()
	if err != nil {
		t.Fatal(err)
	}
	probe, _ := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_type,duration,nb_frames:stream_tags=handler_name", "-of", "csv", f[0]).CombinedOutput()
	t.Logf("%s", probe)
	order := -1
	for _, name := range []string{mixName, "Discord", "Test Game", "Microphone"} {
		at := strings.Index(string(probe), name)
		if at <= order {
			t.Fatalf("track %q missing or out of order", name)
		}
		order = at
	}
	if strings.Contains(string(probe), "Quiet App") {
		t.Fatal("a silent program got a track")
	}
	d, _ := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", f[0]).Output()
	sec, _ := strconv.ParseFloat(strings.TrimSpace(string(d)), 64)
	if sec < 7.5 || sec > 9.5 {
		t.Fatalf("duration %v", sec)
	}
	v, _ := exec.Command("ffmpeg", "-i", f[0], "-vf", "blackdetect=d=0.1:pix_th=0.5", "-an", "-f", "null", "-").CombinedOutput()
	a, _ := exec.Command("ffmpeg", "-i", f[0], "-map", "0:a:0", "-af", "silencedetect=n=-30dB:d=0.1", "-f", "null", "-").CombinedOutput()
	flash := nums(string(v), `black_end:([\d.]+)`)
	beep := nums(string(a), `silence_end: ([\d.]+)`)
	t.Log("flash", flash, "beep", beep)
	if len(flash) < 6 || len(beep) < 6 {
		t.Fatal("too few markers")
	}
	for _, x := range flash[1:6] {
		best := 9.0
		for _, y := range beep {
			if d := y - x; d*d < best*best {
				best = d
			}
		}
		t.Logf("flash %.3f audio-video %+.1f ms", x, best*1000)
		if best > .05 || best < -.05 {
			t.Error("out of sync")
		}
	}
}

func nums(s, re string) (o []float64) {
	for _, m := range regexp.MustCompile(re).FindAllStringSubmatch(s, -1) {
		f, _ := strconv.ParseFloat(m[1], 64)
		o = append(o, f)
	}
	return
}

func TestRestartGivesParts(t *testing.T) {
	c := defaultConfig()
	c.BufferSeconds, c.FPS, c.BitrateMbps, c.OutputFolder = 20, 30, 2, t.TempDir()
	ff, _ := exec.LookPath("ffmpeg")
	e := &Engine{cfg: c, ffmpeg: ff, status: func(string) {}}
	e.start2(t)
	time.Sleep(4 * time.Second)
	exec.Command("pkill", "-f", "color=black:s=320x180").Run()
	time.Sleep(5 * time.Second)
	f, err := e.save(nil)
	e.stop()
	if err != nil || len(f) != 2 {
		t.Fatal(f, err)
	}
}

func TestAudioRing(t *testing.T) {
	r := newAudioRing(1)
	one := make([]int16, 960)
	for i := range one {
		one[i] = 7
	}
	for i := 0; i < 3000; i++ {
		r.write(500+float64(i)*.01+float64(i%3)*.002, one) // jittery timestamps
	}
	for _, s := range r.read(520, 529) {
		if s != 7 {
			t.Fatal("gap from jitter")
		}
	}
	r.write(532, one) // 2 s of real silence
	if s := r.read(531, 531.5); s[100] != 0 {
		t.Fatal("silence not zeroed")
	}
	if s := r.read(532, 532.01); s[100] != 7 {
		t.Fatal("misplaced")
	}
}

func TestAudioRingMemory(t *testing.T) {
	r := newAudioRing(5)
	quiet, loud := make([]int16, 960), make([]int16, 960)
	loud[3] = 9
	for i := 0; i < 6000; i++ { // a minute, with sound only in the last ten seconds
		s := quiet
		if i >= 5000 {
			s = loud
		}
		r.write(100+float64(i)*.01, s)
		if i == 4999 && len(r.chunks) != 0 {
			t.Fatal("silence is using memory")
		}
	}
	if n := len(r.chunks); n < 19 || n > 22 {
		t.Fatal(n, "chunks")
	}
	for i := 0; i < 5000; i++ {
		r.write(160+float64(i)*.01, loud)
	}
	if n := len(r.chunks); n > 42 { // 5 s plus 15 s of slack
		t.Fatal("old sound kept", n)
	}
	if !r.heardSince(205) || r.heardSince(211) {
		t.Fatal("heardSince")
	}
}

// Whenever it's saved, a full buffer gives a clip of its length and less than
// a second more, so a 2 minute buffer always reads 2:00.
func TestClipLength(t *testing.T) {
	const fps = 60
	for save := 0; save < 2*fps; save++ {
		r := &VideoRing{}
		r.setKeep(120)
		total := 125*fps + save
		for i := 0; i < total; i++ {
			pts := float64(i) / fps
			if i%fps == 0 {
				r.gops = append(r.gops, &gop{epoch: 1, firstPTS: pts, offset: 0.02})
				r.trim(pts + 0.02)
			}
			g := r.gops[len(r.gops)-1]
			g.lastPTS, g.arrived = pts, pts+0.02
		}
		now := float64(total)/fps - 0.15 // saving waits a moment for the last frames
		c := r.snapshot(now, 120, 1.0/fps)
		if len(c) != 1 {
			t.Fatal(len(c))
		}
		if d := c[0].end - c[0].start + 1.0/fps; d < 120-1e-6 || d >= 121-1e-6 {
			t.Fatalf("saved %d frames in: %.4f s", total, d)
		}
	}
}

func TestOnlyActiveSources(t *testing.T) {
	const secs = 120
	tone := func(from, length float64, level int16) func(int) int16 {
		return func(i int) int16 {
			if s := float64(i) / rate; s < from || s >= from+length {
				return 0
			}
			return level * int16(1-2*(i/50%2))
		}
	}
	set := &SourceSet{}
	for _, c := range []struct {
		name string
		at   func(int) int16
	}{
		{"music", tone(0, secs, 8000)},
		{"quiet music", tone(0, secs, 150)},
		{"one ding", tone(60, 0.15, 3000)},
		{"ding at the very end", tone(secs-0.1, 0.1, 3000)},
		{"x idle hiss", func(i int) int16 { return int16(i*7%5 - 2) }},
		{"x opening tick", tone(30, 0.004, 9000)},
		{"x nothing", tone(0, 0, 0)},
		{"x before the clip", tone(-5, 4, 8000)},
	} {
		ring := newAudioRing(secs)
		pcm := make([]int16, 960)
		for i := -5 * rate; i < secs*rate; i += 480 {
			for j := range pcm {
				pcm[j] = c.at(i + j/2)
			}
			ring.write(1000+float64(i)/rate, pcm)
		}
		set.add(c.name, 1, ring)
	}
	var got []string
	for _, a := range set.tracks(1000, 1000+secs) {
		got = append(got, a.name)
	}
	if s := strings.Join(got, ","); s != "ding at the very end,music,one ding,quiet music" {
		t.Fatal(s)
	}
}
