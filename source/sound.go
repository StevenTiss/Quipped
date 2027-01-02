package main

// The editor's view of a clip's audio tracks: list them, play them one at a
// time, and mix them again with new volumes.

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type clipTrack struct {
	Track int    `json:"track"` // position among the clip's audio tracks
	Name  string `json:"name"`
}

type clipAudio struct {
	Mixed  bool        `json:"mixed"`  // track 0 already holds every other track
	Tracks []clipTrack `json:"tracks"` // the ones that can be adjusted

	Width    int     `json:"width"`
	Height   int     `json:"height"`
	FPS      float64 `json:"fps"`
	Duration float64 `json:"duration"`
}

var (
	streamLine  = regexp.MustCompile(`^\s*Stream #0:\d+.*?: (\w+): `)
	sizePart    = regexp.MustCompile(`, (\d{2,5})x(\d{2,5})\b`)
	ratePart    = regexp.MustCompile(`, ([\d.]+) fps`)
	lengthPart  = regexp.MustCompile(`Duration: (\d+):(\d+):([\d.]+)`)
	handlerLine = regexp.MustCompile(`^\s*handler_name\s*: (.*)$`)
)

// clipSound reads the track list from FFmpeg's description of the file.
func clipSound(ctx context.Context, ff, file string) clipAudio {
	cmd := exec.CommandContext(ctx, ff, "-hide_banner", "-nostdin", "-i", file)
	hide(cmd)
	out, _ := cmd.CombinedOutput() // it always "fails", as there's no output file
	return parseSound(string(out))
}

func parseSound(text string) clipAudio {
	var names []string
	inAudio := false
	for _, l := range strings.Split(strings.ReplaceAll(text, "\r", ""), "\n") {
		if m := streamLine.FindStringSubmatch(l); m != nil {
			if inAudio = m[1] == "Audio"; inAudio {
				names = append(names, "")
			}
		} else if m := handlerLine.FindStringSubmatch(l); m != nil && inAudio {
			names[len(names)-1] = strings.TrimSpace(m[1])
		}
	}
	a := clipAudio{Tracks: []clipTrack{}}
	num := func(s string) float64 { v, _ := strconv.ParseFloat(s, 64); return v }
	if m := lengthPart.FindStringSubmatch(text); m != nil {
		a.Duration = num(m[1])*3600 + num(m[2])*60 + num(m[3])
	}
	for _, l := range strings.Split(text, "\n") {
		if strings.Contains(l, ": Video: ") {
			if m := sizePart.FindStringSubmatch(l); m != nil {
				a.Width, a.Height = int(num(m[1])), int(num(m[2]))
			}
			if m := ratePart.FindStringSubmatch(l); m != nil {
				a.FPS = num(m[1])
			}
			break
		}
	}
	a.Mixed = len(names) > 1 && names[0] == mixName
	for i, n := range names {
		if i == 0 && a.Mixed {
			continue
		}
		if n == "" || n == "SoundHandler" {
			n = fmt.Sprintf("Track %d", i+1)
		}
		if len(names) == 1 {
			n = mixName
		}
		a.Tracks = append(a.Tracks, clipTrack{i, n})
	}
	return a
}

// soundArgs chooses and labels the audio for a saved clip. The first track is
// always what players should play; the separate ones follow, at their new
// volumes, so the saved clip can be adjusted again.
func soundArgs(a clipAudio, gains map[int]float64) []string {
	gain := func(t clipTrack) float64 {
		if g, ok := gains[t.Track]; ok {
			return g
		}
		return 1
	}
	changed := false
	for _, t := range a.Tracks {
		changed = changed || gain(t) != 1
	}
	var args []string
	switch {
	case len(a.Tracks) == 0:
		return nil
	case !changed && a.Mixed:
		args = append(args, "-map", "0:a:0")
		args = append(args, trackName(0, mixName)...)
		for i, t := range a.Tracks {
			args = append(args, "-map", fmt.Sprintf("0:a:%d", t.Track))
			args = append(args, trackName(i+1, t.Name)...)
		}
		return args
	case len(a.Tracks) == 1 && !a.Mixed:
		if changed {
			args = append(args, "-filter:a", fmt.Sprintf("volume=%.4f", gain(a.Tracks[0])))
		}
		args = append(args, "-map", fmt.Sprintf("0:a:%d", a.Tracks[0].Track))
		return append(args, trackName(0, mixName)...)
	}
	var graph, inputs strings.Builder
	var kept []clipTrack
	for _, t := range a.Tracks {
		if gain(t) == 0 {
			continue // muted: leave it out altogether
		}
		n := len(kept)
		fmt.Fprintf(&graph, "[0:a:%d]volume=%.4f,asplit[m%d][s%d];", t.Track, gain(t), n, n)
		fmt.Fprintf(&inputs, "[m%d]", n)
		kept = append(kept, t)
	}
	if len(kept) == 0 {
		return nil // everything muted: no sound at all
	}
	fmt.Fprintf(&graph, "%samix=inputs=%d:duration=longest:normalize=0[mix]", inputs.String(), len(kept))
	args = append(args, "-filter_complex", graph.String(), "-map", "[mix]")
	args = append(args, trackName(0, mixName)...)
	for i, t := range kept {
		args = append(args, "-map", fmt.Sprintf("[s%d]", i))
		args = append(args, trackName(i+1, t.Name)...)
	}
	return args
}

func (e *Editor) tracks(rw http.ResponseWriter, r *http.Request) {
	p, err := e.path(r.URL.Query().Get("clip"))
	if err != nil {
		http.Error(rw, err.Error(), http.StatusNotFound)
		return
	}
	_, ff := e.settings()
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	reply(rw, clipSound(ctx, ff, p))
}

// ---------- playing one track ----------

// A browser plays only a clip's first audio track, so the others are copied
// out to small files, kept while the app runs.
var trackFiles struct {
	sync.Mutex
	dir  string
	list []string
}

func trackDir() string { return filepath.Join(os.TempDir(), "Quipped-tracks") }

func (e *Editor) audio(rw http.ResponseWriter, r *http.Request) {
	p, err := e.path(r.URL.Query().Get("clip"))
	n, nerr := strconv.Atoi(r.URL.Query().Get("track"))
	if err != nil || nerr != nil || n < 0 || n > 64 {
		http.NotFound(rw, r)
		return
	}
	st, err := os.Stat(p)
	if err != nil {
		http.NotFound(rw, r)
		return
	}
	_, ff := e.settings()
	file, err := trackFile(ff, p, st, n)
	if err != nil {
		http.Error(rw, "that track can't be played", http.StatusNotFound)
		return
	}
	f, err := os.Open(file)
	if err != nil {
		http.NotFound(rw, r)
		return
	}
	defer f.Close()
	rw.Header().Set("Content-Type", "audio/mp4")
	http.ServeContent(rw, r, "", st.ModTime(), f)
}

func trackFile(ff, clip string, st os.FileInfo, n int) (string, error) {
	trackFiles.Lock()
	defer trackFiles.Unlock()
	if trackFiles.dir == "" { // left over from last time
		trackFiles.dir = trackDir()
		os.RemoveAll(trackFiles.dir)
		if err := os.MkdirAll(trackFiles.dir, 0o755); err != nil {
			return "", err
		}
	}
	file := filepath.Join(trackFiles.dir, fmt.Sprintf("%x-%x-%d.m4a", hashName(clip), st.ModTime().UnixNano(), n))
	if _, err := os.Stat(file); err == nil {
		return file, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	part := file + ".part"
	cmd := exec.CommandContext(ctx, ff, "-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-i", clip,
		"-map", fmt.Sprintf("0:a:%d", n), "-c", "copy", "-movflags", "+faststart", "-f", "mp4", part)
	hide(cmd)
	if err := cmd.Run(); err != nil {
		os.Remove(part)
		return "", err
	}
	if err := os.Rename(part, file); err != nil {
		return "", err
	}
	trackFiles.list = append(trackFiles.list, file)
	if len(trackFiles.list) > 60 {
		os.Remove(trackFiles.list[0])
		trackFiles.list = trackFiles.list[1:]
	}
	return file, nil
}

func hashName(s string) uint64 { // FNV-1a
	h := uint64(14695981039346656037)
	for i := 0; i < len(s); i++ {
		h = (h ^ uint64(s[i])) * 1099511628211
	}
	return h
}
