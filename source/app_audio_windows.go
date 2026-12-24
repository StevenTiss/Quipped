package main

// Records each program's sound by itself, using the process loopback capture
// in Windows 11 and late versions of Windows 10. If it isn't available, the normal
// recording of all sound carries on without it.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

var (
	mmdevapi  = systemDLL("mmdevapi")
	version   = systemDLL("version")
	pActivate = mmdevapi.NewProc("ActivateAudioInterfaceAsync")

	pCreateEvent = kernel32.NewProc("CreateEventW")
	pImageName   = kernel32.NewProc("QueryFullProcessImageNameW")
	pVersionSize = version.NewProc("GetFileVersionInfoSizeW")
	pVersionInfo = version.NewProc("GetFileVersionInfoW")
	pVersionGet  = version.NewProc("VerQueryValueW")

	iidUnknown         = guid{0x00000000, 0x0000, 0x0000, [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidAgile           = guid{0x94EA2B94, 0xE9CC, 0x49E0, [8]byte{0xC0, 0xFF, 0xEE, 0x64, 0xCA, 0x8F, 0x5B, 0x90}}
	iidCompletion      = guid{0x41D949AB, 0x9862, 0x444A, [8]byte{0x80, 0xF6, 0xC2, 0x61, 0x33, 0x4D, 0xA5, 0xEB}}
	iidSessionManager2 = guid{0x77AA99A0, 0x1BD6, 0x484F, [8]byte{0x8B, 0xC7, 0x2C, 0x65, 0x4C, 0x9A, 0x9B, 0x6F}}
	iidSessionControl2 = guid{0xBFB7FF88, 0x7239, 0x4FC9, [8]byte{0x8F, 0xA2, 0x07, 0xC9, 0x50, 0xBE, 0x9C, 0x6D}}
)

// splitProblem says why separate recording isn't working, for the settings.
var splitProblem atomic.Value

// ---------- finding programs that use sound ----------

// soundPIDs lists the programs with sound open on the default device.
func soundPIDs(enum *com) (map[int]bool, error) {
	dev, _, err := defaultDevice(enum, true)
	if err != nil {
		return nil, err
	}
	defer dev.release()
	var mgr *com
	if err := dev.call(3, uintptr(unsafe.Pointer(&iidSessionManager2)), 1|4, 0, uintptr(unsafe.Pointer(&mgr))); err != nil {
		return nil, err
	}
	defer mgr.release()
	var list *com
	if err := mgr.call(5, uintptr(unsafe.Pointer(&list))); err != nil {
		return nil, err
	}
	defer list.release()
	var n int32
	if err := list.call(3, uintptr(unsafe.Pointer(&n))); err != nil {
		return nil, err
	}
	pids := map[int]bool{}
	for i := int32(0); i < n; i++ {
		var ctl, ctl2 *com
		if list.call(4, uintptr(i), uintptr(unsafe.Pointer(&ctl))) != nil || ctl == nil {
			continue
		}
		if ctl.call(0, uintptr(unsafe.Pointer(&iidSessionControl2)), uintptr(unsafe.Pointer(&ctl2))) == nil && ctl2 != nil {
			var state int32
			var pid uint32
			ctl2.call(3, uintptr(unsafe.Pointer(&state)))
			ctl2.call(14, uintptr(unsafe.Pointer(&pid)))
			if state != 2 && pid != 0 { // not expired, and not Windows' own sounds
				pids[int(pid)] = true
			}
			ctl2.release()
		}
		ctl.release()
	}
	return pids, nil
}

// programName is the name shown in Task Manager, or else the file name.
func programName(pid int) string {
	h, err := syscall.OpenProcess(0x1000, false, uint32(pid))
	if err != nil {
		return fmt.Sprintf("App %d", pid)
	}
	defer syscall.CloseHandle(h)
	var buf [1024]uint16
	size := uint32(len(buf))
	if r, _, _ := pImageName.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&buf)), uintptr(unsafe.Pointer(&size))); r == 0 {
		return fmt.Sprintf("App %d", pid)
	}
	path := syscall.UTF16ToString(buf[:])
	name := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if d := strings.TrimSpace(fileDescription(path)); d != "" && len(d) <= 60 {
		name = d
	}
	return strings.Map(func(r rune) rune { // it becomes a label inside the MP4
		if r < 32 {
			return -1
		}
		return r
	}, name)
}

func fileDescription(path string) string {
	size, _, _ := pVersionSize.Call(w(path), 0)
	if size == 0 || size > 1<<20 {
		return ""
	}
	info := make([]byte, size)
	if r, _, _ := pVersionInfo.Call(w(path), 0, size, uintptr(unsafe.Pointer(&info[0]))); r == 0 {
		return ""
	}
	var p *uint16
	var n uint32
	if r, _, _ := pVersionGet.Call(uintptr(unsafe.Pointer(&info[0])), w(`\VarFileInfo\Translation`), uintptr(unsafe.Pointer(&p)), uintptr(unsafe.Pointer(&n))); r == 0 || n < 4 || p == nil {
		return ""
	}
	lang := unsafe.Slice(p, 2)
	key := fmt.Sprintf(`\StringFileInfo\%04x%04x\FileDescription`, lang[0], lang[1])
	if r, _, _ := pVersionGet.Call(uintptr(unsafe.Pointer(&info[0])), w(key), uintptr(unsafe.Pointer(&p)), uintptr(unsafe.Pointer(&n))); r == 0 || n == 0 || p == nil {
		return ""
	}
	s := syscall.UTF16ToString(unsafe.Slice(p, n))
	runtime.KeepAlive(info)
	return s
}

func splitMarker() string { return filepath.Join(filepath.Dir(app.cfgPath), "starting-split") }

// captureApps starts a recording for every program that opens a sound session.
func captureApps(ctx context.Context, set *SourceSet, seconds int) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	coInitializeEx.Call(0, 0)
	defer coUninitialize.Call()
	splitProblem.Store("")
	// These calls are the least proven part of the app. A marker file shows the
	// next start if one of them took the whole app down, so it can do without.
	if _, err := os.Stat(splitMarker()); err == nil {
		log.Print("separate sound: skipped, the app stopped while starting it last time")
		splitProblem.Store("Off, because Quipped stopped unexpectedly while starting this. To try again, untick it and save, then tick it and save.")
		return
	}
	// It exists only for the first moments of listing programs, and again for
	// the first ones recorded, so a normal shutdown isn't taken for a crash.
	safeAt := now() + 20
	os.WriteFile(splitMarker(), nil, 0o644)
	defer os.Remove(splitMarker())
	var enum *com
	r, _, _ := coCreateInstance.Call(uintptr(unsafe.Pointer(&clsidEnumerator)), 0, 1|4,
		uintptr(unsafe.Pointer(&iidEnumerator)), uintptr(unsafe.Pointer(&enum)))
	if int32(r) < 0 {
		log.Printf("separate sound: 0x%08X", uint32(r))
		return
	}
	defer enum.release()

	var wg sync.WaitGroup
	defer wg.Wait()
	var mu sync.Mutex
	running, retry := map[int]bool{}, map[int]float64{}
	worked := false
	last := ""
	for sleep(ctx, 500*time.Millisecond) {
		mu.Lock()
		if safeAt > 0 && now() > safeAt {
			safeAt = 0
			os.Remove(splitMarker())
		}
		mu.Unlock()
		pids, err := soundPIDs(enum)
		if err != nil {
			if err.Error() != last {
				last = err.Error()
				log.Printf("separate sound: %v", err)
			}
			continue
		}
		for pid := range pids {
			mu.Lock()
			skip := running[pid] || now() < retry[pid] || len(running) >= 24
			if !skip {
				running[pid] = true
				if !worked {
					os.WriteFile(splitMarker(), nil, 0o644)
					safeAt = now() + 20
				}
			}
			mu.Unlock()
			if skip {
				continue
			}
			wg.Add(1)
			go func(pid int) {
				defer wg.Done()
				src := &appSource{}
				err := captureProcess(ctx, pid, func() *AudioRing {
					name, ring := programName(pid), newAudioRing(seconds)
					src = set.add(name, pid, ring)
					log.Printf("separate sound: recording %s (%d)", name, pid)
					mu.Lock()
					worked = true
					mu.Unlock()
					splitProblem.Store("")
					return ring
				})
				set.end(src)
				mu.Lock()
				delete(running, pid)
				retry[pid] = now() + 15
				if err != nil && ctx.Err() == nil {
					log.Printf("separate sound from %d: %v", pid, err)
					if !worked {
						splitProblem.Store("Windows couldn't record apps separately. This needs Windows 11, or a late version of Windows 10.")
					}
				}
				mu.Unlock()
			}(pid)
		}
		set.prune(now() - float64(seconds) - 5)
	}
}

// ---------- capturing one program ----------

// activation receives the result of ActivateAudioInterfaceAsync. Windows calls
// it on a thread of its own, so everything it needs is kept in a table.
type activation struct {
	vt   *[4]uintptr
	refs int32
	done chan struct{}
}

var (
	activationVT = [4]uintptr{
		syscall.NewCallback(func(this *activation, iid *guid, out *uintptr) uintptr {
			if *iid == iidUnknown || *iid == iidCompletion || *iid == iidAgile {
				atomic.AddInt32(&this.refs, 1)
				*out = uintptr(unsafe.Pointer(this))
				return 0
			}
			*out = 0
			return 0x80004002 // no such interface
		}),
		syscall.NewCallback(func(this *activation) uintptr { return uintptr(atomic.AddInt32(&this.refs, 1)) }),
		syscall.NewCallback(func(this *activation) uintptr { return uintptr(atomic.AddInt32(&this.refs, -1)) }),
		syscall.NewCallback(func(this *activation, op uintptr) uintptr {
			select {
			case this.done <- struct{}{}:
			default:
			}
			return 0
		}),
	}
	// Windows may hold on to a handler for a moment after it's done, so keep
	// them reachable for good. Each is a few bytes, one per program recorded.
	activations struct {
		sync.Mutex
		all []*activation
	}
)

func activate(ctx context.Context, path string, params *blobVariant) (*com, error) {
	if err := pActivate.Find(); err != nil {
		return nil, err
	}
	h := &activation{vt: &activationVT, refs: 1, done: make(chan struct{}, 1)}
	activations.Lock()
	activations.all = append(activations.all, h)
	activations.Unlock()
	var op *com
	r, _, _ := pActivate.Call(w(path), uintptr(unsafe.Pointer(&iidAudioClient)), uintptr(unsafe.Pointer(params)), uintptr(unsafe.Pointer(h)), uintptr(unsafe.Pointer(&op)))
	if int32(r) < 0 || op == nil {
		return nil, fmt.Errorf("couldn't start: 0x%08X", uint32(r))
	}
	defer op.release()
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		return nil, errors.New("Windows didn't answer")
	case <-ctx.Done():
		<-time.After(200 * time.Millisecond)
		return nil, ctx.Err()
	}
	var result int32
	var client *com
	if err := op.call(3, uintptr(unsafe.Pointer(&result)), uintptr(unsafe.Pointer(&client))); err != nil {
		return nil, err
	}
	if result < 0 || client == nil {
		return nil, fmt.Errorf("refused: 0x%08X", uint32(result))
	}
	return client, nil
}

type loopbackParams struct {
	kind int32 // 1 = process loopback
	pid  uint32
	mode int32 // 0 = this process and the ones it started
}

type blobVariant struct {
	vt   uint16
	_    [6]byte
	size uint32
	_    [4]byte
	data *loopbackParams
}

func captureProcess(ctx context.Context, pid int, started func() *AudioRing) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	coInitializeEx.Call(0, 0)
	defer coUninitialize.Call()
	proc, err := syscall.OpenProcess(syscall.SYNCHRONIZE|0x1000, false, uint32(pid))
	if err != nil {
		if proc, err = syscall.OpenProcess(syscall.SYNCHRONIZE, false, uint32(pid)); err != nil {
			proc = 0 // a protected program: try anyway
		}
	}
	if proc != 0 {
		defer syscall.CloseHandle(proc)
	}
	lp := &loopbackParams{1, uint32(pid), 0}
	pv := &blobVariant{vt: 65, size: uint32(unsafe.Sizeof(*lp)), data: lp}
	client, err := activate(ctx, `VAD\Process_Loopback`, pv)
	runtime.KeepAlive(pv)
	if err != nil {
		return err
	}
	defer client.release()
	event, _, _ := pCreateEvent.Call(0, 0, 0, 0)
	defer syscall.CloseHandle(syscall.Handle(event))
	wf := waveFormat{1, 2, rate, rate * 4, 4, 16, 0}
	// Loopback, event driven, converted to our format. 200 ms of slack.
	if err := client.call(3, 0, 0x00020000|0x00040000|0x80000000|0x08000000, 2000000, 0, uintptr(unsafe.Pointer(&wf)), 0); err != nil {
		return err
	}
	if err := client.call(13, event); err != nil {
		return err
	}
	var grab *com
	if err := client.call(14, uintptr(unsafe.Pointer(&iidCapture)), uintptr(unsafe.Pointer(&grab))); err != nil {
		return err
	}
	defer grab.release()
	if err := client.call(10); err != nil {
		return err
	}
	defer client.call(11)
	ring := started()
	for ctx.Err() == nil {
		syscall.WaitForSingleObject(syscall.Handle(event), 100)
		if err := drain(grab, ring); err != nil {
			return err
		}
		if proc != 0 {
			if r, _ := syscall.WaitForSingleObject(proc, 0); r == 0 {
				return nil // the program has closed
			}
		}
	}
	return nil
}
