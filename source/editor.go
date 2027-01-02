package main

// The main window is a web page served only to this PC and shown in an app-style
// browser window: controls on top, clips on the left, the editor in
// the middle, settings on the right. FFmpeg does the cutting; originals are never changed.
// timeline.js is the part of the page for edits on three tracks, and render.go saves them.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed editor.html
var editorPage []byte

//go:embed timeline.js
var timelineScript []byte

type Editor struct {
	settings func() (cfg Config, ffmpeg string)
	reveal   func(file string)
	state    func() any                                    // for the controls and settings
	do       func(action string, body []byte) (any, error) // a button was pressed

	mu       sync.Mutex
	base     string // http://127.0.0.1:port/<secret>/
	keep     string // "port/secret" to reuse, so an open window survives an update
	boot     string // differs on every start
	seen     time.Time
	seenPage string // which page last checked in
	host     string
	frames   map[string][]byte
	order    []string
	slots    chan struct{} // limits how many frame grabs run at once
	job      trimJob
	cancel   context.CancelFunc

	projectFile string // where an unfinished edit is kept
	unsaved     []byte // and its latest contents
}

type trimJob struct {
	State    string  `json:"state"` // "", running, done, failed, cancelled
	Progress float64 `json:"progress"`
	File     string  `json:"file"`
	Error    string  `json:"error"`
}

type trimRequest struct {
	Clip   string          `json:"clip"`
	Start  float64         `json:"start"`
	End    float64         `json:"end"`
	Name   string          `json:"name"`
	Gains  map[int]float64 `json:"gains"`  // volume by audio track number; missing = unchanged
	Height int             `json:"height"` // shrink to this many lines; 0 keeps the original size
}

// url starts the server the first time it's needed. The address contains a
// random secret, so other web pages can't reach it.
func (e *Editor) url() (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.base != "" {
		return e.base, nil
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	key := hex.EncodeToString(raw[:16])
	e.boot = hex.EncodeToString(raw[16:])
	var ln net.Listener
	var err error
	if port, secret, ok := strings.Cut(e.keep, "/"); ok && len(secret) == 32 {
		for i := 0; i < 20 && ln == nil; i++ {
			if ln, err = net.Listen("tcp", "127.0.0.1:"+port); err != nil {
				time.Sleep(200 * time.Millisecond)
			}
		}
		if ln != nil {
			key = secret
		}
	}
	if ln == nil {
		if ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			return "", err
		}
	}
	e.host = ln.Addr().String()
	prefix := "/" + key + "/"
	e.base = "http://" + e.host + prefix
	e.frames = map[string][]byte{}
	e.slots = make(chan struct{}, 3)
	m := http.NewServeMux()
	m.HandleFunc(prefix, func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != prefix {
			http.NotFound(rw, r)
			return
		}
		rw.Header().Set("Content-Type", "text/html; charset=utf-8")
		rw.Write(bytes.Replace(editorPage, []byte("/*timeline.js*/"), timelineScript, 1))
	})
	m.HandleFunc(prefix+"clips", e.clips)
	m.HandleFunc(prefix+"state", func(rw http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.seen = time.Now()
		e.seenPage = r.URL.Query().Get("page")
		e.mu.Unlock()
		reply(rw, map[string]any{"boot": e.boot, "app": e.state()})
	})
	m.HandleFunc(prefix+"do/", e.post(func(rw http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err == nil {
			var v any
			if v, err = e.do(strings.TrimPrefix(r.URL.Path, prefix+"do/"), body); err == nil {
				reply(rw, v)
				return
			}
		}
		http.Error(rw, err.Error(), http.StatusBadRequest)
	}))
	m.HandleFunc(prefix+"video", e.video)
	m.HandleFunc(prefix+"frame", e.frame)
	m.HandleFunc(prefix+"tracks", e.tracks)
	m.HandleFunc(prefix+"audio", e.audio)
	m.HandleFunc(prefix+"job", e.jobStatus)
	m.HandleFunc(prefix+"trim", e.post(e.trim))
	m.HandleFunc(prefix+"render", e.post(e.render))
	m.HandleFunc(prefix+"project", e.project)
	m.HandleFunc(prefix+"cancel", e.post(e.cancelTrim))
	m.HandleFunc(prefix+"reveal", e.post(e.show))
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Host != e.host {
			http.Error(rw, "wrong host", http.StatusForbidden)
			return
		}
		rw.Header().Set("Cache-Control", "no-store")
		rw.Header().Set("Referrer-Policy", "no-referrer")
		rw.Header().Set("X-Content-Type-Options", "nosniff")
		rw.Header().Set("X-Frame-Options", "DENY")
		rw.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		// The page may only talk to Quipped itself.
		rw.Header().Set("Content-Security-Policy", "default-src 'none'; connect-src 'self'; media-src 'self'; img-src 'self' data:; "+
			"script-src 'unsafe-inline'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		m.ServeHTTP(rw, r)
	})}
	go srv.Serve(ln)
	return e.base, nil
}

// handover is what a new version needs to take over the open window.
func (e *Editor) handover() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, port, _ := net.SplitHostPort(e.host)
	p := strings.Split(e.base, "/")
	if len(p) < 5 {
		return ""
	}
	return port + "/" + p[3]
}

// replaced reports whether a page other than the given one has checked in since t.
func (e *Editor) replaced(page string, t time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.seen.After(t) && e.seenPage != page
}

func (e *Editor) seenSince(t time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.seen.After(t)
}

func (e *Editor) windowSeen() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return !e.seen.IsZero()
}

func (e *Editor) post(h http.HandlerFunc) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(rw, "POST only", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(rw, r.Body, 1<<20)
		h(rw, r)
	}
}

func reply(rw http.ResponseWriter, v any) {
	rw.Header().Set("Content-Type", "application/json")
	json.NewEncoder(rw).Encode(v)
}

// path accepts only the plain name of an MP4 inside the recordings folder.
func (e *Editor) path(name string) (string, error) {
	c, _ := e.settings()
	return clipIn(c.OutputFolder, name)
}

func clipIn(dir, name string) (string, error) {
	if name == "" || strings.ContainsAny(name, `/\:`) || !strings.EqualFold(filepath.Ext(name), ".mp4") {
		return "", errors.New("not a clip")
	}
	p := filepath.Join(dir, name)
	if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() {
		return "", errors.New("that clip isn't in the folder any more")
	}
	return p, nil
}

func (e *Editor) clips(rw http.ResponseWriter, r *http.Request) {
	c, _ := e.settings()
	type clip struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
		Time int64  `json:"time"`
	}
	list := []clip{}
	ents, _ := os.ReadDir(c.OutputFolder)
	for _, d := range ents {
		if d.IsDir() || !strings.EqualFold(filepath.Ext(d.Name()), ".mp4") {
			continue
		}
		if st, err := d.Info(); err == nil {
			list = append(list, clip{d.Name(), st.Size(), st.ModTime().UnixMilli()})
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Time > list[j].Time })
	reply(rw, map[string]any{"folder": c.OutputFolder, "fps": c.FPS, "clips": list})
}

func (e *Editor) video(rw http.ResponseWriter, r *http.Request) {
	p, err := e.path(r.URL.Query().Get("clip"))
	if err != nil {
		http.Error(rw, err.Error(), http.StatusNotFound)
		return
	}
	f, err := os.Open(p)
	if err != nil {
		http.Error(rw, err.Error(), http.StatusNotFound)
		return
	}
	defer f.Close()
	st, _ := f.Stat()
	rw.Header().Set("Content-Type", "video/mp4")
	http.ServeContent(rw, r, "", st.ModTime(), f)
}

// frame returns a small JPEG of the clip near time t.
func (e *Editor) frame(rw http.ResponseWriter, r *http.Request) {
	p, err := e.path(r.URL.Query().Get("clip"))
	t, terr := strconv.ParseFloat(r.URL.Query().Get("t"), 64)
	if err != nil || terr != nil || !(t >= 0 && t < 1e6) {
		http.NotFound(rw, r)
		return
	}
	st, err := os.Stat(p)
	if err != nil {
		http.NotFound(rw, r)
		return
	}
	key := fmt.Sprintf("%s|%d|%.2f", p, st.ModTime().UnixNano(), t)
	e.mu.Lock()
	img := e.frames[key]
	e.mu.Unlock()
	if img == nil {
		select {
		case e.slots <- struct{}{}:
			defer func() { <-e.slots }()
		case <-r.Context().Done():
			return
		}
		_, ff := e.settings()
		cx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(cx, ff, "-hide_banner", "-loglevel", "error", "-nostdin", "-noaccurate_seek",
			"-ss", secs(t), "-i", p, "-map", "0:v:0", "-frames:v", "1", "-vf", "scale=-2:90", "-q:v", "5",
			"-c:v", "mjpeg", "-pix_fmt", "yuvj420p", "-f", "image2pipe", "-")
		hide(cmd)
		img, err = cmd.Output()
		if err != nil || len(img) == 0 {
			http.NotFound(rw, r)
			return
		}
		e.mu.Lock()
		if e.frames[key] == nil {
			e.frames[key] = img
			e.order = append(e.order, key)
			if len(e.order) > 600 {
				delete(e.frames, e.order[0])
				e.order = e.order[1:]
			}
		}
		e.mu.Unlock()
	}
	rw.Header().Set("Content-Type", "image/jpeg")
	rw.Write(img)
}

func secs(t float64) string { return strconv.FormatFloat(t, 'f', 4, 64) }

func (e *Editor) jobStatus(rw http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	reply(rw, e.job)
}

func (e *Editor) busy() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.job.State == "running"
}

func (e *Editor) cancelTrim(rw http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	if e.cancel != nil {
		e.cancel()
	}
	e.mu.Unlock()
	reply(rw, true)
}

func (e *Editor) show(rw http.ResponseWriter, r *http.Request) {
	var q struct {
		Clip    string
		Trimmed bool // look in the output folder
	}
	err := json.NewDecoder(r.Body).Decode(&q)
	if err == nil {
		var p string
		c, _ := e.settings()
		dir := c.OutputFolder
		if q.Trimmed {
			dir = c.TrimFolder
		}
		if p, err = clipIn(dir, q.Clip); err == nil {
			e.reveal(p)
			reply(rw, true)
			return
		}
	}
	http.Error(rw, err.Error(), http.StatusBadRequest)
}

func (e *Editor) trim(rw http.ResponseWriter, r *http.Request) {
	fail := func(m string) { http.Error(rw, m, http.StatusBadRequest) }
	var q trimRequest
	if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
		fail("bad request")
		return
	}
	src, err := e.path(q.Clip)
	if err != nil {
		fail(err.Error())
		return
	}
	if !(q.Start >= 0 && q.End-q.Start >= 0.05 && q.End < 1e6) {
		fail("the selection is too short")
		return
	}
	for n, g := range q.Gains {
		if n < 0 || n > 64 || !(g >= 0 && g <= 4) {
			fail("that volume can't be used")
			return
		}
	}
	if q.Height != 0 && (q.Height < 144 || q.Height > 4320 || q.Height%2 != 0) {
		fail("that size can't be used")
		return
	}
	cfg, ff := e.settings()
	if err := e.start(func(ctx context.Context) (string, error) { return e.runTrim(ctx, ff, src, cfg.TrimFolder, q) }); err != nil {
		fail(err.Error())
		return
	}
	reply(rw, true)
}

// start saves a clip in the background, one at a time.
func (e *Editor) start(save func(context.Context) (file string, err error)) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.job.State == "running" {
		return errors.New("another clip is still being saved")
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	e.job = trimJob{State: "running"}
	go func() {
		defer cancel()
		file, err := save(ctx)
		e.mu.Lock()
		defer e.mu.Unlock()
		switch {
		case err == nil:
			e.job = trimJob{State: "done", Progress: 1, File: filepath.Base(file)}
			log.Printf("saved edit %s", file)
		case ctx.Err() != nil:
			e.job = trimJob{State: "cancelled"}
		default:
			e.job = trimJob{State: "failed", Error: err.Error()}
			log.Printf("edit: %v", err)
		}
	}()
	return nil
}

func (e *Editor) progress(p float64) {
	e.mu.Lock()
	e.job.Progress = min(p, 0.99)
	e.mu.Unlock()
}

func (e *Editor) runTrim(ctx context.Context, ff, src, dir string, q trimRequest) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", errors.New("The output folder can't be used: " + err.Error())
	}
	tmp, err := os.MkdirTemp(dir, ".saving-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	part := filepath.Join(tmp, "out.mp4")
	sound := soundArgs(clipSound(ctx, ff, src), q.Gains)
	// Encode again rather than copy: a copied video can only begin at a keyframe.
	for _, enc := range encoders {
		args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
			"-ss", secs(q.Start), "-i", src, "-t", secs(q.End - q.Start), "-map", "0:v:0"}
		args = append(args, sound...)
		args = append(args, enc...)
		args = append(args, "-c:a", "aac", "-b:a", "192k")
		if q.Height > 0 { // the width follows, so the shape stays the same
			args = append(args, "-vf", fmt.Sprintf(`scale=-2:min(ih\,%d):flags=lanczos`, q.Height))
		}
		args = append(args, "-movflags", "+faststart", "-progress", "pipe:1", part)
		if err = e.runFFmpeg(ctx, ff, args, func(t float64) { e.progress(t / (q.End - q.Start)) }); err == nil {
			break
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		log.Printf("trim with %s: %v", enc[1], err)
	}
	if err != nil {
		return "", errors.New("FFmpeg couldn't save the clip. Details are in Quipped's log.")
	}
	base := cleanName(q.Name)
	if base == "" {
		base = strings.TrimSuffix(filepath.Base(src), filepath.Ext(src)) + " trimmed"
	}
	dst := freeName(dir, base)
	return dst, os.Rename(part, dst)
}

func (e *Editor) runFFmpeg(ctx context.Context, ff string, args []string, report func(seconds float64)) error {
	cmd := exec.CommandContext(ctx, ff, args...)
	hide(cmd)
	tree := make(chan func(), 1)
	cmd.Cancel = func() error { (<-tree)(); return cmd.Process.Kill() }
	var errOut tailWriter
	cmd.Stderr = &errOut
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	tree <- ownTree(cmd)
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "out_time_us="); ok {
			if us, err := strconv.ParseFloat(v, 64); err == nil && us > 0 {
				report(us / 1e6)
			}
		}
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("%v %s", err, strings.TrimSpace(errOut.String()))
	}
	return nil
}

// cleanName removes characters Windows doesn't allow in file names.
func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`<>:"/\|?*`, r) {
			return -1
		}
		return r
	}, s)
	if len(s) >= 4 && strings.EqualFold(s[len(s)-4:], ".mp4") {
		s = s[:len(s)-4]
	}
	if r := []rune(s); len(r) > 120 {
		s = string(r[:120])
	}
	s = strings.Trim(s, " .")
	switch u := strings.ToUpper(s); {
	case u == "CON", u == "PRN", u == "AUX", u == "NUL",
		len(u) == 4 && (strings.HasPrefix(u, "COM") || strings.HasPrefix(u, "LPT")):
		s += " clip"
	}
	return s
}

func freeName(dir, base string) string {
	dst := filepath.Join(dir, base+".mp4")
	for n := 2; ; n++ {
		if _, err := os.Stat(dst); os.IsNotExist(err) {
			return dst
		}
		dst = filepath.Join(dir, fmt.Sprintf("%s (%d).mp4", base, n))
	}
}
