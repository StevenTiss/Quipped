package main

// Saving an edit made of several clips on three tracks. The picture is made in
// stretches between the points where something changes, so only the clips showing
// at that moment are ever open. Then the sound is mixed, and both are joined.

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

type editItem struct {
	Clip    string          `json:"clip"`
	Track   int             `json:"track"` // 0 is the bottom one, which shows in front
	Start   float64         `json:"start"` // where it sits on the timeline
	In      float64         `json:"in"`    // the part of the clip that's used
	Out     float64         `json:"out"`
	Opacity float64         `json:"opacity"`
	FadeIn  float64         `json:"fadeIn"` // seconds; picture and sound
	FadeOut float64         `json:"fadeOut"`
	Gains   map[int]float64 `json:"gains"`

	file       string
	info       clipAudio
	from, to   int // on the timeline, in frames
	solid, dim int // between these frames it isn't fading
}

type editRequest struct {
	Name   string     `json:"name"`
	Height int        `json:"height"` // 0 keeps the largest clip's size
	Items  []editItem `json:"items"`
}

const (
	maxItems  = 200
	maxLength = 3600.0 // seconds
)

func (q *editRequest) check() error {
	if len(q.Items) == 0 {
		return errors.New("there's nothing on the timeline")
	}
	if len(q.Items) > maxItems {
		return fmt.Errorf("an edit can have up to %d pieces", maxItems)
	}
	if q.Height != 0 && (q.Height < 144 || q.Height > 4320 || q.Height%2 != 0) {
		return errors.New("that size can't be used")
	}
	for _, it := range q.Items {
		fine := it.Track >= 0 && it.Track < 3 && it.Start >= 0 && it.In >= 0 && it.Out-it.In >= 0.03 &&
			it.Opacity >= 0 && it.Opacity <= 1 && it.FadeIn >= 0 && it.FadeIn <= maxLength && it.FadeOut >= 0 && it.FadeOut <= maxLength
		for n, g := range it.Gains {
			fine = fine && n >= 0 && n <= 64 && g >= 0 && g <= 4
		}
		if !fine {
			return errors.New("something on the timeline can't be used")
		}
		if !(it.Start+it.Out-it.In <= maxLength) {
			return errors.New("an edit can be up to an hour long")
		}
	}
	return nil
}

func (e *Editor) render(rw http.ResponseWriter, r *http.Request) {
	fail := func(m string) { http.Error(rw, m, http.StatusBadRequest) }
	var q editRequest
	if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
		fail("bad request")
		return
	}
	if err := q.check(); err != nil {
		fail(err.Error())
		return
	}
	for i := range q.Items {
		p, err := e.path(q.Items[i].Clip)
		if err != nil {
			fail(q.Items[i].Clip + ": " + err.Error())
			return
		}
		q.Items[i].file = p
	}
	cfg, ff := e.settings()
	if err := e.start(func(ctx context.Context) (string, error) { return e.runEdit(ctx, ff, cfg.TrimFolder, q) }); err != nil {
		fail(err.Error())
		return
	}
	reply(rw, true)
}

type editPlan struct {
	w, h, fps int
	frames    int
	items     []editItem
}

// plan settles the size and frame rate, and puts everything on whole frames.
func plan(q editRequest) (editPlan, error) {
	p := editPlan{items: q.Items}
	for _, it := range q.Items {
		if it.info.Width < 2 || it.info.Height < 2 {
			return p, errors.New(it.Clip + " has no picture that can be used")
		}
		if it.info.Width*it.info.Height > p.w*p.h {
			p.w, p.h = it.info.Width, it.info.Height
		}
		if f := int(math.Round(it.info.FPS)); f > p.fps {
			p.fps = f
		}
	}
	p.fps = clamp(p.fps, 10, 240)
	if q.Height > 0 && q.Height < p.h {
		p.w, p.h = int(math.Round(float64(p.w)*float64(q.Height)/float64(p.h))), q.Height
	}
	p.w, p.h = p.w&^1, p.h&^1
	F := float64(p.fps)
	for i := range p.items {
		it := &p.items[i]
		it.from = int(math.Round(it.Start * F))
		it.to = max(it.from+1, int(math.Round((it.Start+it.Out-it.In)*F)))
		it.In = max(0, it.In+float64(it.from)/F-it.Start) // move the cut along, so pieces still meet exactly
		it.solid = min(it.to, it.from+int(math.Ceil(it.FadeIn*F)))
		it.dim = max(it.from, it.to-int(math.Ceil(it.FadeOut*F)))
		p.frames = max(p.frames, it.to)
	}
	return p, nil
}

type stretch struct {
	from, to int
	layers   []editItem // back to front
	black    bool       // needs a black background
}

// stretches splits the timeline wherever what's showing changes. Clips hidden
// behind a solid one are left out.
func (p editPlan) stretches() []stretch {
	set := map[int]bool{0: true, p.frames: true}
	for _, it := range p.items {
		set[it.from], set[it.to] = true, true
		if it.solid > it.from {
			set[it.solid] = true
		}
		if it.dim < it.to {
			set[it.dim] = true
		}
	}
	var at []int
	for f := range set {
		at = append(at, f)
	}
	sort.Ints(at)
	var out []stretch
	for i := 0; i+1 < len(at); i++ {
		s := stretch{from: at[i], to: at[i+1], black: true}
		for _, it := range p.items {
			if it.from <= s.from && it.to >= s.to && it.Opacity > 0 {
				s.layers = append(s.layers, it)
			}
		}
		// The bottom track (0) is in front, so it comes last.
		sort.SliceStable(s.layers, func(a, b int) bool { return s.layers[a].Track > s.layers[b].Track })
		for n := len(s.layers) - 1; n >= 0; n-- {
			if it := s.layers[n]; it.Opacity >= 0.999 && s.from >= it.solid && s.to <= it.dim {
				s.layers, s.black = s.layers[n:], false
				break
			}
		}
		out = append(out, s)
	}
	return out
}

// pictureArgs is the FFmpeg command for one stretch, up to the encoder.
func (p editPlan) pictureArgs(s stretch) []string {
	F, n := float64(p.fps), s.to-s.from
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
	var g strings.Builder
	last := ""
	if s.black {
		fmt.Fprintf(&g, "color=c=black:s=%dx%d:r=%d,format=yuv420p,trim=end_frame=%d[b];", p.w, p.h, p.fps, n)
		last = "[b]"
	}
	for i, it := range s.layers {
		into := float64(s.from-it.from) / F
		// A quarter of a frame early, so rounding can't skip the first one.
		seek := max(0, min(it.In+into, it.info.Duration-2/F)-0.25/F)
		args = append(args, "-an", "-ss", secs(seek), "-t", secs(float64(n+2)/F), "-i", it.file)
		fmt.Fprintf(&g, "[%d:v:0]fps=%d:start_time=0,scale=%d:%d:force_original_aspect_ratio=decrease:flags=lanczos,pad=%d:%d:-1:-1:black,setsar=1,"+
			"tpad=stop=-1:stop_mode=clone,trim=end_frame=%d", i, p.fps, p.w, p.h, p.w, p.h, n)
		if i == 0 && !s.black {
			fmt.Fprintf(&g, ",format=yuv420p[l0];")
			last = "[l0]"
			continue
		}
		g.WriteString(",format=yuva420p")
		if it.Opacity < 0.999 {
			fmt.Fprintf(&g, ",lutyuv=a=val*%.4f", it.Opacity)
		}
		if s.from < it.solid || s.to > it.dim {
			fmt.Fprintf(&g, ",setpts=PTS+%.6f/TB", into)
			if it.FadeIn > 0 && s.from < it.solid {
				fmt.Fprintf(&g, ",fade=t=in:st=0:d=%.6f:alpha=1", it.FadeIn)
			}
			if it.FadeOut > 0 && s.to > it.dim {
				fmt.Fprintf(&g, ",fade=t=out:st=%.6f:d=%.6f:alpha=1", float64(it.to-it.from)/F-it.FadeOut, it.FadeOut)
			}
			fmt.Fprintf(&g, ",setpts=PTS-%.6f/TB", into)
		}
		fmt.Fprintf(&g, "[l%d];%s[l%d]overlay=format=yuv420[o%d];", i, last, i, i)
		last = fmt.Sprintf("[o%d]", i)
	}
	fmt.Fprintf(&g, "%sformat=yuv420p,trim=end_frame=%d[v]", last, n)
	return append(args, "-filter_complex", g.String(), "-map", "[v]")
}

// encoders are tried in order until one works on this PC.
var encoders = [][]string{
	{"-c:v", "h264_nvenc", "-preset", "p5", "-rc", "vbr", "-cq", "20", "-b:v", "0"},
	{"-c:v", "h264_amf", "-quality", "quality", "-rc", "cqp", "-qp_i", "19", "-qp_p", "21"},
	{"-c:v", "h264_qsv", "-preset", "medium", "-global_quality", "20"},
	{"-c:v", "libx264", "-preset", "veryfast", "-crf", "18", "-pix_fmt", "yuv420p"},
}

func (e *Editor) runEdit(ctx context.Context, ff, dir string, q editRequest) (string, error) {
	known := map[string]clipAudio{}
	for i := range q.Items {
		it := &q.Items[i]
		if _, ok := known[it.file]; !ok {
			known[it.file] = clipSound(ctx, ff, it.file)
		}
		it.info = known[it.file]
	}
	p, err := plan(q)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", errors.New("The output folder can't be used: " + err.Error())
	}
	tmp, err := os.MkdirTemp(dir, ".saving-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)

	total := float64(p.frames) / float64(p.fps)
	failed := errors.New("FFmpeg couldn't save the edit. Details are in Quipped's log.")
	var list strings.Builder
	enc := 0
	for i, s := range p.stretches() {
		name := fmt.Sprintf("%04d.ts", i)
		base, done := p.pictureArgs(s), float64(s.from)/float64(p.fps)
		for {
			args := append(append([]string{}, base...), encoders[enc]...)
			args = append(args, "-bf", "0", "-r", fmt.Sprint(p.fps), "-muxdelay", "0", "-muxpreload", "0", "-progress", "pipe:1", filepath.Join(tmp, name))
			err := e.runFFmpeg(ctx, ff, args, func(t float64) { e.progress(0.9 * (done + t) / total) })
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			log.Printf("edit with %s: %v", encoders[enc][1], err)
			if i > 0 || enc+1 == len(encoders) { // every piece has to come from the same one
				return "", failed
			}
			enc++
		}
		fmt.Fprintf(&list, "file '%s'\nduration %.6f\n", name, float64(s.to-s.from)/float64(p.fps))
	}
	index := filepath.Join(tmp, "list.txt")
	if err := os.WriteFile(index, []byte(list.String()), 0o644); err != nil {
		return "", err
	}
	tracks, err := p.mix(ctx, ff, tmp, func(x float64) { e.progress(0.9 + 0.06*x) })
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("edit sound: %v", err)
			err = failed
		}
		return "", err
	}
	part := filepath.Join(tmp, "out.mp4")
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-f", "concat", "-safe", "0", "-i", index}
	for _, t := range tracks {
		args = append(args, "-f", "f32le", "-ar", fmt.Sprint(rate), "-ac", "2", "-i", t.file)
	}
	args = append(args, "-map", "0:v:0", "-c:v", "copy")
	for i, t := range tracks {
		args = append(args, "-map", fmt.Sprintf("%d:a:0", i+1))
		args = append(args, trackName(i, t.name)...)
	}
	args = append(args, "-c:a", "aac", "-b:a", "192k", "-movflags", "+faststart", "-progress", "pipe:1", part)
	if err := e.runFFmpeg(ctx, ff, args, func(t float64) { e.progress(0.96 + 0.03*t/total) }); err != nil {
		if ctx.Err() == nil {
			log.Printf("edit: %v", err)
			err = failed
		}
		return "", err
	}
	base := cleanName(q.Name)
	if base == "" {
		base = strings.TrimSuffix(q.Items[0].Clip, filepath.Ext(q.Items[0].Clip)) + " edited"
	}
	dst := freeName(dir, base)
	return dst, os.Rename(part, dst)
}

// ---------- sound ----------

type mixFile struct {
	name, file string
	f          *os.File
}

// mix adds up everything's sound in files as long as the edit: first all of it
// together, then each program on its own so the result can be adjusted again.
func (p editPlan) mix(ctx context.Context, ff, tmp string, report func(float64)) (out []mixFile, err error) {
	defer func() {
		for _, m := range out {
			m.f.Close()
		}
	}()
	size := int64(p.frames) * rate / int64(p.fps) * 8
	open := func(name string) (*os.File, error) {
		for _, m := range out {
			if m.name == name {
				return m.f, nil
			}
		}
		file := filepath.Join(tmp, fmt.Sprintf("sound%d.raw", len(out)))
		f, err := os.Create(file)
		if err == nil {
			out = append(out, mixFile{name, file, f})
			err = f.Truncate(size)
		}
		return f, err
	}
	separate := false
	for _, it := range p.items {
		separate = separate || len(it.info.Tracks) > 1 || it.info.Mixed
	}
	for i, it := range p.items {
		type job struct {
			track int
			gain  float64
			into  []string
		}
		var jobs []job
		changed := false
		for _, t := range it.info.Tracks {
			g, ok := it.Gains[t.Track]
			changed = changed || ok && g != 1
		}
		whole := it.info.Mixed && !changed // its own mix has everything already
		if whole {
			jobs = append(jobs, job{0, 1, []string{mixName}})
		}
		for _, t := range it.info.Tracks {
			g, ok := it.Gains[t.Track]
			if !ok {
				g = 1
			}
			if g == 0 {
				continue
			}
			j := job{track: t.Track, gain: g}
			if !whole {
				j.into = append(j.into, mixName)
			}
			if separate {
				name := t.Name
				if name == mixName {
					name = "Other sound"
				}
				j.into = append(j.into, name)
			}
			jobs = append(jobs, j)
		}
		for _, j := range jobs {
			var files []*os.File
			for _, name := range j.into {
				f, err := open(name)
				if err != nil {
					return out, err
				}
				files = append(files, f)
			}
			if err := p.addSound(ctx, ff, it, j.track, j.gain, files, size); err != nil {
				return out, err
			}
		}
		report(float64(i+1) / float64(len(p.items)))
	}
	return out, nil
}

// addSound adds one of a clip's audio tracks to the given files, at its place.
func (p editPlan) addSound(ctx context.Context, ff string, it editItem, track int, gain float64, files []*os.File, size int64) error {
	length := float64(it.to-it.from) / float64(p.fps)
	filter := fmt.Sprintf("aresample=%d:async=1:first_pts=0,volume=%.4f", rate, gain)
	if it.FadeIn > 0 {
		filter += fmt.Sprintf(",afade=t=in:st=0:d=%.6f", it.FadeIn)
	}
	if it.FadeOut > 0 {
		filter += fmt.Sprintf(",afade=t=out:st=%.6f:d=%.6f", max(0, length-it.FadeOut), it.FadeOut)
	}
	cmd := exec.CommandContext(ctx, ff, "-hide_banner", "-loglevel", "error", "-nostdin", "-vn", "-ss", fmt.Sprintf("%.6f", it.In), "-t", fmt.Sprintf("%.6f", length), "-i", it.file,
		"-map", fmt.Sprintf("0:a:%d", track), "-af", filter, "-ac", "2", "-f", "f32le", "pipe:1")
	hide(cmd)
	var errOut tailWriter
	cmd.Stderr = &errOut
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	at := int64(it.from) * rate / int64(p.fps) * 8
	end := min(size, int64(it.to)*rate/int64(p.fps)*8)
	in := bufio.NewReaderSize(pipe, 1<<18)
	add, have := make([]byte, 1<<18), make([]byte, 1<<18)
	var ioErr error
	for at < end && ioErr == nil {
		n, rerr := io.ReadFull(in, add[:min(int64(len(add)), end-at)])
		n &^= 7
		for _, f := range files {
			if _, ioErr = f.ReadAt(have[:n], at); ioErr != nil {
				break
			}
			for i := 0; i < n; i += 4 {
				sum := math.Float32frombits(binary.LittleEndian.Uint32(have[i:])) + math.Float32frombits(binary.LittleEndian.Uint32(add[i:]))
				binary.LittleEndian.PutUint32(have[i:], math.Float32bits(sum))
			}
			if _, ioErr = f.WriteAt(have[:n], at); ioErr != nil {
				break
			}
		}
		at += int64(n)
		if rerr != nil {
			break
		}
	}
	io.Copy(io.Discard, in)
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("%v %s", err, strings.TrimSpace(errOut.String()))
	}
	return ioErr
}

// ---------- keeping an unfinished edit ----------

// project keeps the edit in progress, so closing the window doesn't lose it.
func (e *Editor) project(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		e.mu.Lock()
		b := e.unsaved
		e.mu.Unlock()
		if b == nil && e.projectFile != "" {
			b, _ = os.ReadFile(e.projectFile)
		}
		if !json.Valid(b) {
			b = []byte("null")
		}
		rw.Header().Set("Content-Type", "application/json")
		rw.Write(b)
		return
	}
	e.post(func(rw http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil || !json.Valid(b) {
			http.Error(rw, "bad request", http.StatusBadRequest)
			return
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		e.unsaved = b
		if e.projectFile != "" {
			if string(b) == "null" {
				os.Remove(e.projectFile)
			} else if err := os.WriteFile(e.projectFile, b, 0o644); err != nil {
				log.Printf("keeping the edit: %v", err)
			}
		}
		reply(rw, true)
	})(rw, r)
}
