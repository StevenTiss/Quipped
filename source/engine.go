package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Engine owns the capture process, the audio threads and the buffers.
type Engine struct {
	cfg    Config
	ffmpeg string
	video  VideoRing
	sys    *AudioRing
	mic    *AudioRing
	apps   SourceSet
	cancel context.CancelFunc
	wg     sync.WaitGroup
	saveMu sync.Mutex
	status func(string) // tray status line
}

type pipeline struct {
	name  string
	input string // extra filters after the capture source
	enc   []string
}

func pipelines(c Config) []pipeline {
	br := strconv.Itoa(c.BitrateMbps) + "M"
	max := strconv.Itoa(c.BitrateMbps*3/2+1) + "M"
	rc := []string{"-b:v", br, "-maxrate", max, "-bufsize", max}
	with := func(a ...string) []string { return append(a, rc...) }
	nv := with("-c:v", "h264_nvenc", "-preset", "p4", "-rc", "vbr", "-delay", "0", "-forced-idr", "1")
	amf := with("-c:v", "h264_amf", "-usage", "lowlatency_high_quality")
	amfOld := with("-c:v", "h264_amf", "-usage", "transcoding", "-quality", "balanced")
	dl := downloadFilter
	return []pipeline{
		{"NVIDIA (GPU)", "", nv},
		{"NVIDIA", dl, nv},
		{"AMD (GPU)", "", amf},
		{"AMD", dl, amf},
		{"AMD", dl, amfOld},
		{"Intel", dl, with("-c:v", "h264_qsv", "-preset", "veryfast", "-async_depth", "1")},
		{"CPU", dl, with("-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency")},
	}
}

func captureArgs(c Config, p pipeline) []string {
	a := []string{"-hide_banner", "-loglevel", "error", "-nostdin",
		"-f", "lavfi", "-i", captureSource(c) + p.input}
	a = append(a, p.enc...)
	return append(a, "-r", strconv.Itoa(c.FPS), "-g", strconv.Itoa(c.FPS), "-bf", "0")
}

// probe finds an encoder that works by trying each for a moment.
func (e *Engine) probe(ctx context.Context) (pipeline, error) {
	var why []string
	for _, p := range pipelines(e.cfg) {
		msg, err := e.try(ctx, p)
		if err == nil {
			log.Printf("encoder: %s", p.name)
			encoderChosen(p)
			return p, nil
		}
		if ctx.Err() != nil {
			return p, ctx.Err()
		}
		log.Printf("encoder %s unavailable: %v: %s", p.name, err, msg)
		why = append(why, p.name)
	}
	return pipeline{}, fmt.Errorf("screen capture failed (tried %s)", strings.Join(why, ", "))
}

func (e *Engine) try(ctx context.Context, p pipeline) (string, error) {
	cx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cx, e.ffmpeg, append(captureArgs(e.cfg, p), "-frames:v", "10", "-f", "null", "-")...)
	hide(cmd)
	out, err := cmd.CombinedOutput()
	msg, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n") // the first line holds the cause
	return msg, err
}

func (e *Engine) start() {
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	e.video.setKeep(float64(e.cfg.BufferSeconds))
	run := func(f func(context.Context)) {
		e.wg.Add(1)
		go func() { defer e.wg.Done(); f(ctx) }()
	}
	if e.cfg.SystemAudio {
		e.sys = newAudioRing(e.cfg.BufferSeconds)
		run(func(c context.Context) { captureAudio(c, e.sys, true, "") })
		if e.cfg.SplitAudio {
			run(func(c context.Context) { captureApps(c, &e.apps, e.cfg.BufferSeconds) })
		}
	}
	if e.cfg.Microphone {
		e.mic = newAudioRing(e.cfg.BufferSeconds)
		run(func(c context.Context) { captureAudio(c, e.mic, false, e.cfg.MicDevice) })
	}
	run(e.videoLoop)
}

func (e *Engine) stop() {
	if e.cancel != nil {
		e.cancel()
		e.wg.Wait()
		e.cancel = nil
	}
}

// videoLoop restarts capture after display changes, sleep, or a driver reset.
// While the PC is locked, capture can't work at all, so it checks back gently
// with the encoder that worked before instead of trying everything each time.
func (e *Engine) videoLoop(ctx context.Context) {
	var p pipeline
	known := false // p has worked
	fails := 0
	for ctx.Err() == nil {
		if !known || fails > 0 && fails%40 == 0 { // now and then, look for another way
			if fails == 0 {
				e.status("Starting…")
			}
			q, err := e.probe(ctx)
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				p, known, fails = q, true, 0
			}
		} else if fails > 0 {
			if _, err := e.try(ctx, p); err == nil {
				log.Print("capture is working again")
				fails = 0
			}
		}
		if !known || fails > 0 {
			if fails++; fails == 2 {
				log.Print("can't capture the screen for now; checking back")
			}
			e.status("Waiting for the screen")
			sleep(ctx, backoff(fails))
			continue
		}
		e.status(fmt.Sprintf("Buffering last %s · %s", dur(e.cfg.BufferSeconds), p.name))
		began := now()
		err := e.runCapture(ctx, p)
		if ctx.Err() != nil {
			return
		}
		log.Printf("capture stopped, restarting: %v", err)
		if now()-began < 5 {
			fails = 1
		}
		sleep(ctx, 700*time.Millisecond)
	}
}

// backoff grows from 1 second to 8 between tries.
func backoff(fails int) time.Duration {
	if fails > 4 {
		fails = 4
	}
	return time.Second << (fails - 1)
}

func (e *Engine) runCapture(parent context.Context, p pipeline) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	args := append(captureArgs(e.cfg, p), "-bsf:v", "dump_extra=freq=keyframe",
		"-flush_packets", "1", "-progress", "pipe:2", "-stats_period", "1", "-f", "mpegts", "pipe:1")
	cmd := exec.CommandContext(ctx, e.ffmpeg, args...)
	hide(cmd)
	var errOut tailWriter
	recording.reset()
	cmd.Stderr = &progressFilter{meter: &recording, errs: &errOut}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	tree := make(chan func(), 1)
	cmd.Cancel = func() error { (<-tree)(); return cmd.Process.Kill() }
	if err := cmd.Start(); err != nil {
		return err
	}
	tree <- ownTree(cmd)
	began := now()
	go func() { // a stalled capture would otherwise go unnoticed
		for sleep(ctx, time.Second) {
			last := e.video.lastArrival()
			if last < began {
				last = began + 5
			}
			if now()-last > 6 {
				log.Print("capture stalled")
				cancel()
			}
		}
	}()
	rd := e.video.newReader()
	buf := make([]byte, 256<<10)
	for {
		n, err := out.Read(buf)
		if n > 0 {
			rd.feed(buf[:n], now())
		}
		if err != nil || ctx.Err() != nil {
			break
		}
	}
	cancel()
	err = cmd.Wait()
	return fmt.Errorf("%v %s", err, errOut.String())
}

var errEmpty = errors.New("the buffer is still empty, try again in a few seconds")

// save writes the buffer to MP4. onSnapshot runs once the clip is secured in
// memory, so a confirmation sound never ends up in the clip.
func (e *Engine) save(onSnapshot func()) ([]string, error) {
	t := now()
	stamp := time.Now().Format("2006-01-02 15-04-05")
	time.Sleep(150 * time.Millisecond) // let the last moments drain through
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	clips := e.video.snapshot(t, float64(e.cfg.BufferSeconds), 1/float64(e.cfg.FPS))
	if len(clips) == 0 {
		return nil, errEmpty
	}
	tracks := make([][]audioTrack, len(clips))
	shift := float64(e.cfg.AudioOffsetMs) / 1000
	for i, c := range clips {
		tracks[i] = e.audioTracks(c.start-shift, c.end+1/float64(e.cfg.FPS)-shift)
	}
	if onSnapshot != nil {
		onSnapshot()
	}
	if err := os.MkdirAll(e.cfg.OutputFolder, 0o755); err != nil {
		return nil, err
	}
	var files []string
	for i, c := range clips {
		name := "Clip " + stamp
		if len(clips) > 1 {
			name += fmt.Sprintf(" part %d", i+1)
		}
		f, err := e.mux(name, c, tracks[i])
		if err != nil {
			return files, err
		}
		files = append(files, f)
	}
	return files, nil
}

// mixName marks a first track that already holds every sound. Players use the
// first track; the editor uses the separate ones after it.
const mixName = "All sound"

func (e *Engine) audioTracks(start, end float64) []audioTrack {
	if e.sys == nil && e.mic == nil {
		return nil
	}
	var all, mic []int16
	if e.mic != nil {
		mic = e.mic.read(start, end)
		all = mic
	}
	if e.sys != nil {
		all = e.sys.read(start, end)
		if mic != nil {
			all = mix(all, mic)
		}
	}
	out := []audioTrack{{mixName, all}}
	if e.cfg.SplitAudio && e.sys != nil {
		out = append(out, e.apps.tracks(start, end)...)
		if mic != nil && !inaudible(mic) {
			out = append(out, audioTrack{"Microphone", mic})
		}
	}
	return out
}

func (e *Engine) mux(name string, c videoClip, tracks []audioTrack) (string, error) {
	tmp, err := os.MkdirTemp(e.cfg.OutputFolder, ".saving-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	// The video goes straight from memory into FFmpeg, with no copy on disk.
	args := []string{"-hide_banner", "-loglevel", "error", "-y", "-f", "mpegts", "-i", "pipe:0"}
	maps := []string{"-map", "0:v:0"}
	for i, s := range tracks {
		w := filepath.Join(tmp, fmt.Sprintf("a%d.wav", i))
		if err := writeWAV(w, s.pcm); err != nil {
			return "", err
		}
		args = append(args, "-i", w)
		maps = append(maps, "-map", fmt.Sprintf("%d:a:0", i+1))
		maps = append(maps, trackName(i, s.name)...)
	}
	part := filepath.Join(tmp, "out.mp4")
	args = append(args, maps...)
	args = append(args, "-c:v", "copy", "-c:a", "aac", "-b:a", "192k", "-movflags", "+faststart", part)
	cmd := exec.Command(e.ffmpeg, args...)
	hide(cmd)
	cmd.Stdin = c.reader()
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("saving failed: %v %s", err, strings.TrimSpace(string(out)))
	}
	dst := freeName(e.cfg.OutputFolder, name)
	return dst, os.Rename(part, dst)
}

// ---------- helpers ----------

// trackName labels audio track i. MP4 keeps the label as its "handler name".
func trackName(i int, name string) []string {
	used := "0"
	if i == 0 {
		used = "default"
	}
	return []string{fmt.Sprintf("-metadata:s:a:%d", i), "handler_name=" + name, fmt.Sprintf("-disposition:a:%d", i), used}
}

type tailWriter struct {
	mu sync.Mutex
	b  []byte
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.b = append(w.b, p...)
	if len(w.b) > 4096 {
		w.b = append([]byte(nil), w.b[len(w.b)-4096:]...)
	}
	return len(p), nil
}
func (w *tailWriter) String() string { w.mu.Lock(); defer w.mu.Unlock(); return string(w.b) }

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func dur(s int) string {
	if s >= 60 && s%60 == 0 {
		return fmt.Sprintf("%d min", s/60)
	}
	return fmt.Sprintf("%d s", s)
}

// cappedLog is the log file, started afresh when it gets big. The previous one
// is kept beside it.
type cappedLog struct {
	path string
	mu   sync.Mutex
	f    *os.File
	size int64
}

func (l *cappedLog) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil && l.size > 1<<20 {
		l.f.Close()
		l.f = nil
		os.Rename(l.path, l.path+".old")
	}
	if l.f == nil {
		f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return len(b), nil // never let logging get in the way
		}
		l.f, l.size = f, 0
		if st, err := f.Stat(); err == nil {
			l.size = st.Size()
		}
	}
	n, _ := l.f.Write(b)
	l.size += int64(n)
	return len(b), nil
}
