package main

import (
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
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

// ---------- sampling ----------

var usage struct {
	sync.Mutex
	last Usage
	at   time.Time
	busy bool
}

// currentUsage returns the latest figure and refreshes it every 2 seconds. It
// isn't refreshed while nobody can see it, so it costs nothing then.
func currentUsage(visible bool) Usage {
	usage.Lock()
	defer usage.Unlock()
	if visible && !usage.busy && time.Since(usage.at) > 1900*time.Millisecond {
		usage.busy = true
		go func() {
			var bytes uint64
			for p := range ourPIDs() {
				bytes += memoryOf(p)
			}
			usage.Lock()
			usage.last = Usage{MemoryMB: int(bytes >> 20)}
			usage.at, usage.busy = time.Now(), false
			usage.Unlock()
		}()
	}
	return usage.last
}
