package main

import (
	"strconv"
	"strings"
	"sync"
)

// Usage is what Quipped and its recorder are using, for the status line.
type Usage struct {
	MemoryMB int                `json:"memoryMB"`
	GPU      float64            `json:"gpu"`      // percent of what the card's 3D side can do; -1 = not known
	Raw      float64            `json:"raw"`      // the same before allowing for clock speed
	Clock    int                `json:"clock"`    // MHz now; 0 = not known, so GPU is unadjusted
	MaxClock int                `json:"maxClock"` // MHz at most
	Engines  map[string]float64 `json:"engines"`  // busy percent by kind of engine
	Resting  bool               `json:"resting"`  // the card has slowed down to save power
}

// adjust scales a busy percentage by how fast the card is running: 40% busy at
// a quarter of full speed is 10% of what it could do.
func (u *Usage) adjust(raw float64, clock, max int) {
	u.Raw, u.GPU = raw, raw
	if raw >= 0 && clock > 0 && max > 0 {
		u.Clock, u.MaxClock = clock, max
		if clock < max {
			u.GPU = raw * float64(clock) / float64(max)
		}
	}
}

type gpuClocks struct{ core, coreMax, mem, memMax int } // MHz; 0 = not known

// restMeter decides whether the card is resting: running slowly with no other
// program working it hard. Busy percentages mean little then. It changes its
// mind only after two readings in a row, so the display doesn't flicker.
type restMeter struct {
	resting bool
	against int
}

func (m *restMeter) update(c gpuClocks, others float64) bool {
	slow := c.core > 0 && c.coreMax > 0 && c.core*100 < c.coreMax*75 ||
		c.mem > 0 && c.memMax > 0 && c.mem*100 < c.memMax*75
	// A card held back by heat or power is slow too, but others keep it busy.
	if now := slow && others < 50; now == m.resting {
		m.against = 0
	} else if m.against++; m.against >= 2 {
		m.resting, m.against = now, 0
	}
	return m.resting
}

type gpuSample struct {
	name  string // pid_1234_luid_0x0_0xD3B5_phys_0_eng_3_engtype_VideoEncode
	value float64
}

// gpuLoad adds up our processes on each GPU engine. It returns the load on the
// 3D side, which games compete for, and every kind of engine separately. With
// two graphics cards it looks at the one doing the video encoding.
func gpuLoad(samples []gpuSample, pids map[int]bool) (float64, map[string]float64) {
	cards := map[string]map[string]float64{} // card -> engine -> load
	for _, s := range samples {
		rest, ok := strings.CutPrefix(s.name, "pid_")
		if !ok {
			continue
		}
		id, engine, ok := strings.Cut(rest, "_")
		pid, err := strconv.Atoi(id)
		if !ok || err != nil || !pids[pid] || s.value <= 0 {
			continue
		}
		card, _, _ := strings.Cut(engine, "_eng_")
		if cards[card] == nil {
			cards[card] = map[string]float64{}
		}
		cards[card][engine] += s.value
	}
	var best map[string]float64
	for _, engines := range cards {
		kinds := map[string]float64{}
		for engine, v := range engines {
			_, kind, _ := strings.Cut(engine, "engtype_")
			if v = min100(v); v > kinds[kind] {
				kinds[kind] = v
			}
		}
		if best == nil || kinds["VideoEncode"] > best["VideoEncode"] ||
			kinds["VideoEncode"] == best["VideoEncode"] && shaderLoad(kinds) > shaderLoad(best) {
			best = kinds
		}
	}
	return shaderLoad(best), best
}

// shaderLoad covers graphics and compute work, which share the same cores.
func shaderLoad(kinds map[string]float64) float64 {
	sum := 0.0
	for k, v := range kinds {
		if k == "3D" || k == "Cuda" || strings.HasPrefix(k, "Compute") || strings.HasPrefix(k, "Graphics") {
			sum += v
		}
	}
	return min100(sum)
}

func min100(v float64) float64 {
	if v > 100 {
		return 100
	}
	return v
}

// ---------- recording rate ----------

// rateMeter reads FFmpeg's progress reports. FFmpeg repeats a frame whenever a
// new one isn't ready in time, so only frames that aren't repeats count.
type rateMeter struct {
	mu         sync.Mutex
	frame, dup int
	points     []ratePoint
}

type ratePoint struct {
	t     float64
	fresh int
}

var recording rateMeter

func (m *rateMeter) reset() { m.mu.Lock(); m.frame, m.dup, m.points = 0, 0, nil; m.mu.Unlock() }

// line takes one line of FFmpeg output and reports whether it was progress.
func (m *rateMeter) line(s string, t float64) bool {
	k, v, ok := strings.Cut(strings.TrimSpace(s), "=")
	if !ok || strings.ContainsAny(k, " :[") {
		return false
	}
	n, _ := strconv.Atoi(strings.TrimSpace(v))
	m.mu.Lock()
	defer m.mu.Unlock()
	switch k {
	case "frame":
		m.frame = n
	case "dup_frames":
		m.dup = n
	case "progress":
		m.points = append(m.points, ratePoint{t, m.frame - m.dup})
		for len(m.points) > 2 && m.points[1].t <= t-5 {
			m.points = m.points[1:]
		}
	case "fps", "bitrate", "total_size", "out_time_us", "out_time_ms", "out_time", "drop_frames", "speed":
	default:
		return strings.HasPrefix(k, "stream_")
	}
	return true
}

// perSecond is the rate over the last 5 seconds, or -1 if it isn't known yet.
func (m *rateMeter) perSecond(now float64, target int) float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.points) < 4 || now-m.points[len(m.points)-1].t > 4 {
		return -1
	}
	a, b := m.points[0], m.points[len(m.points)-1]
	r := float64(b.fresh-a.fresh) / (b.t - a.t)
	if r > float64(target)*0.985 { // reports arrive a little unevenly
		r = float64(target)
	}
	if r < 0 {
		r = 0
	}
	return r
}

// progressFilter keeps progress reports out of the error text.
type progressFilter struct {
	meter *rateMeter
	errs  *tailWriter
	part  string
}

func (p *progressFilter) Write(b []byte) (int, error) {
	p.part += string(b)
	for {
		i := strings.IndexByte(p.part, '\n')
		if i < 0 {
			break
		}
		line := p.part[:i+1]
		p.part = p.part[i+1:]
		if !p.meter.line(line, now()) {
			p.errs.Write([]byte(line))
		}
	}
	return len(b), nil
}
