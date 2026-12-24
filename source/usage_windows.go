package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

var (
	pdh         = systemDLL("pdh")
	pPdhOpen    = pdh.NewProc("PdhOpenQueryW")
	pPdhAdd     = pdh.NewProc("PdhAddEnglishCounterW")
	pPdhCollect = pdh.NewProc("PdhCollectQueryData")
	pPdhArray   = pdh.NewProc("PdhGetFormattedCounterArrayW")
	pPdhClose   = pdh.NewProc("PdhCloseQuery")
	pMemoryInfo = kernel32.NewProc("K32GetProcessMemoryInfo")
	pQueryJob   = kernel32.NewProc("QueryInformationJobObject")
)

// ---------- the processes FFmpeg runs as ----------

type procJob struct{ handle uintptr }

var jobs struct {
	sync.Mutex
	m map[*procJob]bool
}

func trackJob(h uintptr) *procJob {
	j := &procJob{h}
	jobs.Lock()
	defer jobs.Unlock()
	if jobs.m == nil {
		jobs.m = map[*procJob]bool{}
	}
	jobs.m[j] = true
	return j
}

// end stops everything in the job. Calling it again does nothing.
func (j *procJob) end() {
	jobs.Lock()
	defer jobs.Unlock()
	j.endLocked()
}

func (j *procJob) endLocked() {
	if jobs.m[j] {
		delete(jobs.m, j)
		pTerminateJob.Call(j.handle, 1)
		syscall.CloseHandle(syscall.Handle(j.handle))
	}
}

// ourPIDs lists this app and the FFmpeg processes it is running.
func ourPIDs() map[int]bool {
	pids := map[int]bool{os.Getpid(): true}
	jobs.Lock()
	defer jobs.Unlock()
	for j := range jobs.m {
		if ids, ok := j.list(); ok && len(ids) == 0 {
			j.endLocked() // finished by itself
		} else {
			for _, id := range ids {
				pids[id] = true
			}
		}
	}
	return pids
}

func (j *procJob) list() (ids []int, ok bool) {
	var list [33]uint64 // two 32-bit counts, then the ids
	r, _, _ := pQueryJob.Call(j.handle, 3, uintptr(unsafe.Pointer(&list)), unsafe.Sizeof(list), 0)
	if r == 0 {
		return nil, false
	}
	for i := 0; i < int(list[0]>>32) && i < 32; i++ {
		ids = append(ids, int(list[1+i]))
	}
	return ids, true
}

// memoryOf returns bytes in physical memory, as Task Manager counts them where
// Windows offers that figure.
func memoryOf(pid int) uint64 {
	h, err := syscall.OpenProcess(0x1000, false, uint32(pid)) // query limited information
	if err != nil {
		return 0
	}
	defer syscall.CloseHandle(h)
	for _, size := range []uint32{96, 80} { // the longer form is newer
		var m [12]uint64 // PROCESS_MEMORY_COUNTERS_EX2
		*(*uint32)(unsafe.Pointer(&m)) = size
		if r, _, _ := pMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&m)), uintptr(size)); r != 0 {
			if size == 96 && m[10] > 0 {
				return m[10] // private working set
			}
			return m[2] // working set
		}
	}
	return 0
}

// ---------- GPU counters ----------

type gpuCounters struct {
	query, counter uintptr
	pids           string // processes the counters were opened for
	ready          bool   // a rate needs two readings
	failed         bool
	samples        []gpuSample
	ours           map[int]bool
}

func (g *gpuCounters) close() {
	if g.query != 0 {
		pPdhClose.Call(g.query)
	}
	g.query, g.ready = 0, false
}

func (g *gpuCounters) read(pids map[int]bool) (float64, map[string]float64) {
	if g.failed {
		return -1, nil
	}
	ids := []int{}
	for p := range pids {
		ids = append(ids, p)
	}
	sort.Ints(ids)
	if key := fmt.Sprint(ids); key != g.pids { // reopen so new processes are included
		g.close()
		g.pids = key
	}
	if g.query == 0 {
		var q, c uintptr
		r, _, _ := pPdhOpen.Call(0, 0, uintptr(unsafe.Pointer(&q)))
		if r == 0 {
			r, _, _ = pPdhAdd.Call(q, w(`\GPU Engine(*)\Utilization Percentage`), 0, uintptr(unsafe.Pointer(&c)))
			if r != 0 {
				pPdhClose.Call(q)
			}
		}
		if r != 0 {
			log.Printf("GPU use isn't available on this PC: 0x%08X", uint32(r))
			g.failed = true
			return -1, nil
		}
		g.query, g.counter = q, c
	}
	if r, _, _ := pPdhCollect.Call(g.query); r != 0 {
		g.close()
		return -1, nil
	}
	if !g.ready {
		g.ready = true
		return -1, nil
	}
	var size, count uint32
	const format = 0x200 | 0x8000 // as float64, uncapped
	pPdhArray.Call(g.counter, format, uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)), 0)
	if size == 0 {
		return 0, nil
	}
	size += 4096 // in case more engines appear between the two calls
	buf := make([]uint64, size/8+1)
	r, _, _ := pPdhArray.Call(g.counter, format, uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)), uintptr(unsafe.Pointer(&buf[0])))
	if r != 0 {
		return -1, nil
	}
	base := uintptr(unsafe.Pointer(&buf[0]))
	text := unsafe.Slice((*uint16)(unsafe.Pointer(&buf[0])), len(buf)*4)
	var out []gpuSample
	for i := 0; i < int(count) && i*3+2 < len(buf); i++ { // name pointer, status, value
		at := (uintptr(buf[i*3]) - base) / 2
		if uint32(buf[i*3+1]) > 1 || at >= uintptr(len(text)) {
			continue
		}
		end := at
		for end < uintptr(len(text)) && text[end] != 0 {
			end++
		}
		out = append(out, gpuSample{syscall.UTF16ToString(text[at:end]), *(*float64)(unsafe.Pointer(&buf[i*3+2]))})
	}
	g.samples, g.ours = out, pids
	return gpuLoad(out, pids)
}

// others is the 3D load of every other program at the last reading.
func (g *gpuCounters) others() float64 {
	if g.samples == nil {
		return -1
	}
	rest := map[int]bool{}
	for _, s := range g.samples {
		var pid int
		if n, _ := fmt.Sscanf(s.name, "pid_%d_", &pid); n == 1 && !g.ours[pid] {
			rest[pid] = true
		}
	}
	v, _ := gpuLoad(g.samples, rest)
	return v
}

// safeRead keeps a fault in this optional figure from stopping the recorder.
func (g *gpuCounters) safeRead(pids map[int]bool) (top float64, engines map[string]float64) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("GPU use: %v", r)
			g.failed, top, engines = true, -1, nil
		}
	}()
	return g.read(pids)
}

// ---------- NVIDIA clock speed ----------

var nvidia struct {
	once     sync.Once
	device   uintptr
	clock    *syscall.LazyProc
	maxClock *syscall.LazyProc
}

// nvidiaClock returns the card's clocks now and at most, or zeros without an
// NVIDIA driver or with more than one NVIDIA card.
func nvidiaClock() gpuClocks {
	nvidia.once.Do(func() {
		for _, p := range []string{
			filepath.Join(os.Getenv("SystemRoot"), `System32\nvml.dll`),
			filepath.Join(os.Getenv("ProgramFiles"), `NVIDIA Corporation\NVSMI\nvml.dll`),
		} {
			if _, err := os.Stat(p); err != nil {
				continue
			}
			dll := syscall.NewLazyDLL(p)
			start, count, get := dll.NewProc("nvmlInit_v2"), dll.NewProc("nvmlDeviceGetCount_v2"), dll.NewProc("nvmlDeviceGetHandleByIndex_v2")
			nvidia.clock, nvidia.maxClock = dll.NewProc("nvmlDeviceGetClockInfo"), dll.NewProc("nvmlDeviceGetMaxClockInfo")
			for _, f := range []*syscall.LazyProc{start, count, get, nvidia.clock, nvidia.maxClock} {
				if f.Find() != nil {
					return
				}
			}
			var n uint32
			var dev uintptr
			if r, _, _ := start.Call(); uint32(r) != 0 {
				return
			}
			if r, _, _ := count.Call(uintptr(unsafe.Pointer(&n))); uint32(r) != 0 || n != 1 {
				return
			}
			if r, _, _ := get.Call(0, uintptr(unsafe.Pointer(&dev))); uint32(r) == 0 {
				nvidia.device = dev
			}
			return
		}
	})
	if nvidia.device == 0 {
		return gpuClocks{}
	}
	read := func(kind uintptr) (int, int) {
		var clock, max uint32
		r1, _, _ := nvidia.clock.Call(nvidia.device, kind, uintptr(unsafe.Pointer(&clock)))
		r2, _, _ := nvidia.maxClock.Call(nvidia.device, kind, uintptr(unsafe.Pointer(&max)))
		if uint32(r1) != 0 || uint32(r2) != 0 {
			return 0, 0
		}
		return int(clock), int(max)
	}
	var c gpuClocks
	c.core, c.coreMax = read(0)
	c.mem, c.memMax = read(2)
	return c
}

// ---------- sampling ----------

var lastPipeline atomic.Value // pipeline: the encoder that worked

var usage struct {
	sync.Mutex
	last Usage
	at   time.Time
	busy bool
	gpu  gpuCounters
	rest restMeter
}

// currentUsage returns the latest figures and refreshes them every 2 seconds.
// They aren't refreshed while nobody can see them, so they cost nothing then.
func currentUsage(visible bool) Usage {
	usage.Lock()
	defer usage.Unlock()
	if visible && !usage.busy && time.Since(usage.at) > 1900*time.Millisecond {
		usage.busy = true
		stale := time.Since(usage.at) > 10*time.Second
		go func() {
			pids := ourPIDs()
			var bytes uint64
			for p := range pids {
				bytes += memoryOf(p)
			}
			if stale {
				usage.gpu.close() // don't average over the time the window was closed
			}
			load, engines := usage.gpu.safeRead(pids)
			u := Usage{MemoryMB: int(bytes >> 20), Engines: engines}
			var c gpuClocks
			if p, ok := lastPipeline.Load().(pipeline); ok && strings.HasPrefix(p.name, "NVIDIA") {
				c = nvidiaClock()
			}
			u.adjust(load, c.core, c.coreMax)
			u.Resting = usage.rest.update(c, usage.gpu.others())
			usage.Lock()
			usage.last = u
			usage.at, usage.busy = time.Now(), false
			usage.Unlock()
		}()
	}
	return usage.last
}
