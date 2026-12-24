package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// ---------- settings ----------

type Config struct {
	Hotkey         string `json:"hotkey"`
	BufferSeconds  int    `json:"bufferSeconds"`
	FPS            int    `json:"fps"`
	BitrateMbps    int    `json:"bitrateMbps"`
	Monitor        int    `json:"monitor"` // 0 = first display
	ShowCursor     bool   `json:"showCursor"`
	SystemAudio    bool   `json:"systemAudio"`
	Microphone     bool   `json:"microphone"`
	MicDevice      string `json:"micDevice"`     // empty = whatever Windows uses by default
	MicName        string `json:"micName"`       // to show while it is unplugged
	SplitAudio     bool   `json:"splitAudio"`    // also keep each program and the mic as its own track
	AudioOffsetMs  int    `json:"audioOffsetMs"` // positive = play audio later
	SoundOnSave    bool   `json:"soundOnSave"`
	MinimizeToTray bool   `json:"minimizeToTray"`
	OutputFolder   string `json:"outputFolder"` // recordings
	TrimFolder     string `json:"trimFolder"`   // trimmed clips
	FFmpegPath     string `json:"ffmpegPath"`   // empty = find automatically
}

func defaultConfig() Config {
	home, _ := os.UserHomeDir()
	return Config{Hotkey: "Alt+F10", BufferSeconds: 120, FPS: 60, BitrateMbps: 25,
		ShowCursor: true, SystemAudio: true, SplitAudio: true, SoundOnSave: true, MinimizeToTray: true,
		OutputFolder: filepath.Join(home, "Videos", "Quipped")}
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func loadConfig(path string) (Config, error) {
	c := defaultConfig()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		c.limit()
		return c, saveConfig(path, c)
	}
	if err != nil {
		c.limit()
		return c, err
	}
	if len(b) > 3 && b[0] == 0xEF { // Notepad may add a BOM
		b = b[3:]
	}
	if err := json.Unmarshal(b, &c); err != nil {
		c = defaultConfig()
		c.limit()
		return c, err
	}
	c.limit()
	return c, nil
}

func (c *Config) limit() {
	c.BufferSeconds = clamp(c.BufferSeconds, 5, 1200)
	c.FPS = clamp(c.FPS, 10, 240)
	c.BitrateMbps = clamp(c.BitrateMbps, 1, 200)
	c.Monitor = clamp(c.Monitor, 0, 15)
	if c.OutputFolder == "" {
		c.OutputFolder = defaultConfig().OutputFolder
	}
	if c.TrimFolder == "" {
		c.TrimFolder = filepath.Join(c.OutputFolder, "Output")
	}
}

func saveConfig(path string, c Config) error {
	b, _ := json.MarshalIndent(c, "", "  ")
	os.MkdirAll(filepath.Dir(path), 0o755)
	return os.WriteFile(path, b, 0o644)
}

// ---------- video ring: encoded H.264 in MPEG-TS, split at keyframes ----------
// All times are seconds on one monotonic clock (now()).

type gop struct {
	epoch    int // changes whenever the capture process restarts
	header   []byte
	data     []byte
	firstPTS float64
	lastPTS  float64
	offset   float64 // smallest (arrival - pts): maps pts to the clock
	arrived  float64
}

type VideoRing struct {
	mu    sync.Mutex
	gops  []*gop
	keep  float64
	epoch int
	last  float64
}

func (r *VideoRing) setKeep(s float64) { r.mu.Lock(); r.keep = s; r.mu.Unlock() }
func (r *VideoRing) clear()            { r.mu.Lock(); r.gops = nil; r.mu.Unlock() }
func (r *VideoRing) lastArrival() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

// A tsReader splits one capture process's output into GOPs.
type tsReader struct {
	ring     *VideoRing
	epoch    int
	rest     []byte
	pat, pmt []byte
	pmtPID   int
	vidPID   int
	cur      *gop
	havePTS  bool
	prevPTS  int64
	wrap     int64
}

func (r *VideoRing) newReader() *tsReader {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.epoch++
	return &tsReader{ring: r, epoch: r.epoch, pmtPID: -1, vidPID: -1}
}

func (t *tsReader) feed(b []byte, arrival float64) {
	t.ring.mu.Lock()
	defer t.ring.mu.Unlock()
	t.rest = append(t.rest, b...)
	i := 0
	for len(t.rest)-i >= 188 {
		if t.rest[i] != 0x47 {
			i++
			continue
		}
		t.packet(t.rest[i:i+188], arrival)
		i += 188
	}
	t.rest = append(t.rest[:0], t.rest[i:]...)
}

func (t *tsReader) packet(p []byte, arrival float64) {
	pid := int(p[1]&0x1f)<<8 | int(p[2])
	start := p[1]&0x40 != 0
	afc := p[3] >> 4 & 3
	pay := 4
	key := false
	if afc&2 != 0 {
		if p[4] > 0 {
			key = p[5]&0x40 != 0
		}
		pay = 5 + int(p[4])
	}
	if afc&1 == 0 || pay >= 188 {
		if pid == t.vidPID && t.cur != nil {
			t.cur.data = append(t.cur.data, p...)
		}
		return
	}
	body := p[pay:]
	if pid == 0 {
		t.pat = append([]byte(nil), p...)
		if s := section(body); len(s) >= 12 {
			t.pmtPID = int(s[10]&0x1f)<<8 | int(s[11])
		}
		return
	}
	if pid == t.pmtPID {
		t.pmt = append([]byte(nil), p...)
		if s := section(body); len(s) >= 12 {
			q := 12 + (int(s[10]&0x0f)<<8 | int(s[11]))
			if q+3 <= len(s) {
				t.vidPID = int(s[q+1]&0x1f)<<8 | int(s[q+2])
			}
		}
		return
	}
	if pid != t.vidPID || t.pmt == nil {
		return
	}
	t.ring.last = arrival
	if start && len(body) >= 14 && body[7]&0x80 != 0 {
		raw := int64(body[9]>>1&7)<<30 | int64(body[10])<<22 | int64(body[11]>>1)<<15 |
			int64(body[12])<<7 | int64(body[13]>>1)
		if t.havePTS && raw < t.prevPTS-(1<<32) { // the 33-bit clock wraps every 26.5 h
			t.wrap += 1 << 33
		}
		t.havePTS, t.prevPTS = true, raw
		pts := float64(raw+t.wrap) / 90000
		if key {
			t.cur = &gop{epoch: t.epoch, firstPTS: pts, lastPTS: pts, offset: arrival - pts,
				header: append(append([]byte(nil), t.pat...), t.pmt...)}
			t.ring.gops = append(t.ring.gops, t.cur)
			t.ring.trim(arrival)
		}
		if t.cur != nil {
			t.cur.lastPTS = pts
			t.cur.arrived = arrival
			if o := arrival - pts; o < t.cur.offset {
				t.cur.offset = o
			}
		}
	}
	if t.cur != nil {
		t.cur.data = append(t.cur.data, p...)
	}
}

func section(b []byte) []byte {
	n := int(b[0]) + 1
	if n >= len(b) {
		return nil
	}
	return b[n:]
}

// trim drops a GOP once everything in it is older than the buffer length.
func (r *VideoRing) trim(t float64) {
	n := 0
	for n < len(r.gops)-1 && r.gops[n].arrived < t-r.keep {
		n++
	}
	if n > 0 {
		r.gops = append([]*gop(nil), r.gops[n:]...)
	}
}

type videoClip struct {
	parts      [][]byte // shared with the buffer: what's already written never changes
	start, end float64  // on the now() clock
}

func (c videoClip) reader() io.Reader {
	rs := make([]io.Reader, len(c.parts))
	for i, p := range c.parts {
		rs[i] = bytes.NewReader(p)
	}
	return io.MultiReader(rs...)
}

// snapshot returns the last `secs` seconds, one clip per uninterrupted capture.
func (r *VideoRing) snapshot(t, secs, frame float64) []videoClip {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []videoClip
	for i := 0; i < len(r.gops); {
		j := i
		off := r.gops[i].offset
		for j < len(r.gops) && r.gops[j].epoch == r.gops[i].epoch {
			if r.gops[j].offset < off {
				off = r.gops[j].offset
			}
			j++
		}
		run := r.gops[i:j]
		i = j
		for len(run) > 0 && run[0].arrived < t-secs {
			run = run[1:]
		}
		// A clip can only start at a keyframe, one a second. Take the shortest that
		// still covers the whole buffer length, so it runs under a second over.
		for len(run) > 1 && run[len(run)-1].lastPTS-run[1].firstPTS+frame >= secs-1e-6 {
			run = run[1:]
		}
		if len(run) == 0 || run[len(run)-1].lastPTS-run[0].firstPTS < 0.5 {
			continue
		}
		c := videoClip{start: run[0].firstPTS + off, end: run[len(run)-1].lastPTS + off}
		c.parts = append(c.parts, run[0].header)
		for _, g := range run {
			c.parts = append(c.parts, g.data)
		}
		out = append(out, c)
	}
	return out
}

// ---------- audio ring: 48 kHz stereo s16, addressed by clock time ----------

const rate = 48000

const chunkFrames = rate / 2

// AudioRing holds the last few minutes of one sound source in half-second
// chunks. Silent stretches take no memory, so quiet sources cost nothing.
type AudioRing struct {
	mu     sync.Mutex
	keep   int64 // frames
	chunks map[int64][]int16
	end    int64 // absolute frame index after the newest sample
	seen   bool
}

func newAudioRing(seconds int) *AudioRing {
	return &AudioRing{keep: int64(seconds+15) * rate, chunks: map[int64][]int16{}}
}

// write stores samples captured at time t. Small timing jitter is ignored so
// packets join seamlessly; a real gap (silence, device change) stays silent.
func (a *AudioRing) write(t float64, s []int16) {
	a.mu.Lock()
	defer a.mu.Unlock()
	pos := int64(t * rate)
	if !a.seen {
		a.end, a.seen = pos, true
	}
	if d := pos - a.end; d > rate/33 {
		a.end = pos
	} else if d < -rate/33 { // overlaps audio already stored: drop the overlap
		skip := -d * 2
		if skip >= int64(len(s)) {
			return
		}
		s = s[skip:]
	}
	first := a.end / chunkFrames
	for len(s) >= 2 {
		id, at := a.end/chunkFrames, a.end%chunkFrames
		n := chunkFrames - at
		if m := int64(len(s) / 2); m < n {
			n = m
		}
		part := s[:n*2]
		c := a.chunks[id]
		if c == nil && !silent(part) {
			c = make([]int16, chunkFrames*2)
			a.chunks[id] = c
		}
		if c != nil {
			copy(c[at*2:], part)
		}
		a.end += n
		s = s[n*2:]
	}
	if a.end/chunkFrames != first || len(a.chunks) == 1 {
		oldest := (a.end - a.keep) / chunkFrames
		for id := range a.chunks {
			if id < oldest {
				delete(a.chunks, id)
			}
		}
	}
}

func silent(s []int16) bool {
	for _, v := range s {
		if v != 0 {
			return false
		}
	}
	return true
}

// inaudible reports whether a source did nothing worth a track of its own.
// Idle programs often send faint noise, or a tick as they open the sound
// device, so it takes 30 ms in all of something above -60 dB to count.
func inaudible(s []int16) bool {
	const faint, window, enough = 33, rate / 100 * 2, 3
	loud := 0
	for i := 0; i < len(s); i += window {
		for _, v := range s[i:min(i+window, len(s))] {
			if v > faint || v < -faint {
				if loud++; loud == enough {
					return false
				}
				break
			}
		}
	}
	return true
}

func (a *AudioRing) read(start, end float64) []int16 {
	from := int64(start * rate)
	n := int64((end - start) * rate)
	out := make([]int16, n*2)
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := int64(0); i < n; {
		p := from + i
		id, at := p/chunkFrames, p%chunkFrames
		m := chunkFrames - at
		if m > n-i {
			m = n - i
		}
		if c := a.chunks[id]; c != nil {
			copy(out[i*2:(i+m)*2], c[at*2:])
		}
		i += m
	}
	return out
}

// heardSince reports whether anything was recorded after time t.
func (a *AudioRing) heardSince(t float64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id := range a.chunks {
		if (id+1)*chunkFrames > int64(t*rate) {
			return true
		}
	}
	return false
}

// ---------- separate sources ----------

type audioTrack struct {
	name string
	pcm  []int16
}

// SourceSet holds one ring per program that makes sound.
type SourceSet struct {
	mu   sync.Mutex
	list []*appSource
}

type appSource struct {
	name string
	pid  int
	ring *AudioRing
	gone bool // the program has ended; kept until its sound is out of the buffer
}

func (s *SourceSet) add(name string, pid int, ring *AudioRing) *appSource {
	a := &appSource{name: name, pid: pid, ring: ring}
	s.mu.Lock()
	s.list = append(s.list, a)
	s.mu.Unlock()
	return a
}

// prune forgets programs that ended before time t.
func (s *SourceSet) prune(t float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keep := s.list[:0]
	for _, a := range s.list {
		if !a.gone || a.ring.heardSince(t) {
			keep = append(keep, a)
		}
	}
	for i := len(keep); i < len(s.list); i++ {
		s.list[i] = nil
	}
	s.list = keep
}

func (s *SourceSet) end(a *appSource) { s.mu.Lock(); a.gone = true; s.mu.Unlock() }

const maxTracks = 12

// tracks returns what each program played, one track per program name. The
// ones that couldn't be heard are left out.
func (s *SourceSet) tracks(start, end float64) []audioTrack {
	s.mu.Lock()
	list := append([]*appSource(nil), s.list...)
	s.mu.Unlock()
	var out []audioTrack
	at := map[string]int{}
	for _, a := range list {
		if !a.ring.heardSince(start) {
			continue
		}
		pcm := a.ring.read(start, end)
		if inaudible(pcm) {
			if !silent(pcm) {
				log.Printf("no track for %s: too quiet to hear", a.name)
			}
			continue
		}
		if i, ok := at[a.name]; ok { // several processes of one program
			out[i].pcm = mix(out[i].pcm, pcm)
		} else if len(out) < maxTracks {
			at[a.name] = len(out)
			out = append(out, audioTrack{a.name, pcm})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return strings.ToLower(out[i].name) < strings.ToLower(out[j].name) })
	return out
}

func mix(a, b []int16) []int16 {
	out := make([]int16, len(a))
	for i := range a {
		out[i] = int16(clamp(int(a[i])+int(b[i]), -32768, 32767))
	}
	return out
}

func writeWAV(path string, s []int16) error {
	h := make([]byte, 44)
	copy(h, "RIFF")
	binary.LittleEndian.PutUint32(h[4:], uint32(36+len(s)*2))
	copy(h[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(h[16:], 16)
	binary.LittleEndian.PutUint16(h[20:], 1)
	binary.LittleEndian.PutUint16(h[22:], 2)
	binary.LittleEndian.PutUint32(h[24:], rate)
	binary.LittleEndian.PutUint32(h[28:], rate*4)
	binary.LittleEndian.PutUint16(h[32:], 4)
	binary.LittleEndian.PutUint16(h[34:], 16)
	copy(h[36:], "data")
	binary.LittleEndian.PutUint32(h[40:], uint32(len(s)*2))
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(f, 1<<16)
	w.Write(h)
	var b [2]byte
	for _, v := range s {
		b[0], b[1] = byte(v), byte(uint16(v)>>8)
		w.Write(b[:])
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
