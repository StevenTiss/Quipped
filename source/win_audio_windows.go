package main

// WASAPI capture through raw COM calls: loopback for what you hear, or the mic.

import (
	"context"
	"fmt"
	"log"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

type guid struct {
	a    uint32
	b, c uint16
	d    [8]byte
}

var (
	ole32            = systemDLL("ole32")
	coInitializeEx   = ole32.NewProc("CoInitializeEx")
	coUninitialize   = ole32.NewProc("CoUninitialize")
	coCreateInstance = ole32.NewProc("CoCreateInstance")
	coTaskMemFree    = ole32.NewProc("CoTaskMemFree")

	clsidEnumerator = guid{0xBCDE0395, 0xE52F, 0x467C, [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E}}
	iidEnumerator   = guid{0xA95664D2, 0x9614, 0x4F35, [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6}}
	iidAudioClient  = guid{0x1CB9AD4C, 0xDBFA, 0x4C32, [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2}}
	iidCapture      = guid{0xC8ADBD64, 0xE71E, 0x48A0, [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17}}
)

// com is a COM object: a pointer to a pointer to its method table.
type com struct{ vt *[32]uintptr }

// The directive keeps pointer arguments on the heap and alive during the call.
//
//go:uintptrescapes
func (o *com) call(i int, args ...uintptr) error {
	r, _, _ := syscall.SyscallN(o.vt[i], append([]uintptr{uintptr(unsafe.Pointer(o))}, args...)...)
	if int32(r) < 0 {
		return fmt.Errorf("audio call %d: 0x%08X", i, uint32(r))
	}
	return nil
}

func (o *com) release() {
	if o != nil {
		o.call(2)
	}
}

type waveFormat struct {
	tag, channels         uint16
	rate, bytesPerSec     uint32
	align, bits, extraLen uint16
}

func defaultDevice(enum *com, loopback bool) (*com, string, error) {
	flow := uintptr(1) // eCapture
	if loopback {
		flow = 0 // eRender
	}
	var dev *com
	if err := enum.call(4, flow, 0, uintptr(unsafe.Pointer(&dev))); err != nil {
		return nil, "", err
	}
	var id *uint16
	if err := dev.call(5, uintptr(unsafe.Pointer(&id))); err != nil {
		dev.release()
		return nil, "", err
	}
	s := syscall.UTF16ToString(unsafe.Slice(id, wlen(id)+1))
	coTaskMemFree.Call(uintptr(unsafe.Pointer(id)))
	return dev, s, nil
}

func wlen(p *uint16) int {
	n := 0
	for *(*uint16)(unsafe.Add(unsafe.Pointer(p), n*2)) != 0 {
		n++
	}
	return n
}

// captureAudio records one device, or follows the default one if none is named,
// and picks up again after a change. A named microphone is never swapped for
// another: while it is unplugged, nothing is recorded from it.
func captureAudio(ctx context.Context, ring *AudioRing, loopback bool, device string) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	coInitializeEx.Call(0, 0)
	defer coUninitialize.Call()
	last := ""
	for ctx.Err() == nil {
		err := captureDevice(ctx, ring, loopback, device)
		if err != nil && err.Error() != last {
			last = err.Error()
			log.Printf("audio (system sound=%v): %v", loopback, err)
		}
		sleep(ctx, 500*time.Millisecond)
	}
}

func captureDevice(ctx context.Context, ring *AudioRing, loopback bool, device string) error {
	var enum *com
	r, _, _ := coCreateInstance.Call(uintptr(unsafe.Pointer(&clsidEnumerator)), 0, 1|4,
		uintptr(unsafe.Pointer(&iidEnumerator)), uintptr(unsafe.Pointer(&enum)))
	if int32(r) < 0 {
		return fmt.Errorf("audio system unavailable: 0x%08X", uint32(r))
	}
	defer enum.release()
	var dev *com
	var id string
	var err error
	if device == "" {
		dev, id, err = defaultDevice(enum, loopback)
	} else if err = enum.call(5, w(device), uintptr(unsafe.Pointer(&dev))); err != nil {
		err = fmt.Errorf("the chosen microphone isn't connected: %v", err)
	}
	if err != nil {
		return err
	}
	defer dev.release()
	var client *com
	if err := dev.call(3, uintptr(unsafe.Pointer(&iidAudioClient)), 1|4, 0, uintptr(unsafe.Pointer(&client))); err != nil {
		return err
	}
	defer client.release()
	// AUTOCONVERTPCM | SRC_DEFAULT_QUALITY: Windows resamples to our format.
	flags := uintptr(0x80000000 | 0x08000000)
	if loopback {
		flags |= 0x00020000
	}
	wf := waveFormat{1, 2, rate, rate * 4, 4, 16, 0}
	if err := client.call(3, 0, flags, 2000000, 0, uintptr(unsafe.Pointer(&wf)), 0); err != nil { // 200 ms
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
	log.Printf("audio capture running (system sound=%v)", loopback)

	check := now() + 2
	for sleep(ctx, 10*time.Millisecond) {
		if err := drain(grab, ring); err != nil {
			return err
		}
		if device == "" && now() > check {
			check = now() + 2
			d, cur, err := defaultDevice(enum, loopback)
			if err != nil {
				return err
			}
			d.release()
			if cur != id {
				return nil // default device changed: reopen on the new one
			}
		}
	}
	return nil
}

// drain moves everything a capture client has ready into the ring.
func drain(grab *com, ring *AudioRing) error {
	for {
		var n uint32
		if err := grab.call(5, uintptr(unsafe.Pointer(&n))); err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		var data *int16
		var frames, fl uint32
		var qpc uint64
		if err := grab.call(3, uintptr(unsafe.Pointer(&data)), uintptr(unsafe.Pointer(&frames)),
			uintptr(unsafe.Pointer(&fl)), 0, uintptr(unsafe.Pointer(&qpc))); err != nil {
			return err
		}
		if frames > 0 {
			at := float64(qpc) / 1e7 // same clock as now()
			if t := now(); fl&4 != 0 || at < t-2 || at > t+0.5 {
				at = t - float64(frames)/rate
			}
			if fl&2 != 0 || data == nil {
				ring.write(at, make([]int16, frames*2))
			} else {
				ring.write(at, unsafe.Slice(data, frames*2))
			}
		}
		if err := grab.call(4, uintptr(frames)); err != nil {
			return err
		}
	}
}

// ---------- choosing a microphone ----------

type micInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

var (
	propVariantClear = ole32.NewProc("PropVariantClear")

	friendlyName = struct {
		fmt guid
		pid uint32
	}{guid{0xA45C254E, 0xDF1C, 0x4EFD, [8]byte{0x80, 0x20, 0x67, 0xD1, 0x46, 0xA8, 0x50, 0xE0}}, 14}
)

// listMics returns the microphones that are connected now.
func listMics() ([]micInfo, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if r, _, _ := coInitializeEx.Call(0, 0); int32(r) >= 0 {
		defer coUninitialize.Call()
	}
	var enum, all *com
	r, _, _ := coCreateInstance.Call(uintptr(unsafe.Pointer(&clsidEnumerator)), 0, 1|4,
		uintptr(unsafe.Pointer(&iidEnumerator)), uintptr(unsafe.Pointer(&enum)))
	if int32(r) < 0 {
		return nil, fmt.Errorf("audio system unavailable: 0x%08X", uint32(r))
	}
	defer enum.release()
	if err := enum.call(3, 1, 1, uintptr(unsafe.Pointer(&all))); err != nil { // microphones, connected
		return nil, err
	}
	defer all.release()
	var n uint32
	if err := all.call(3, uintptr(unsafe.Pointer(&n))); err != nil {
		return nil, err
	}
	out := []micInfo{}
	for i := uint32(0); i < n; i++ {
		var dev *com
		if all.call(4, uintptr(i), uintptr(unsafe.Pointer(&dev))) != nil || dev == nil {
			continue
		}
		var id *uint16
		if dev.call(5, uintptr(unsafe.Pointer(&id))) == nil && id != nil {
			m := micInfo{ID: syscall.UTF16ToString(unsafe.Slice(id, wlen(id)+1)), Name: "Microphone"}
			coTaskMemFree.Call(uintptr(unsafe.Pointer(id)))
			if s := deviceName(dev); s != "" {
				m.Name = s
			}
			out = append(out, m)
		}
		dev.release()
	}
	return out, nil
}

func deviceName(dev *com) string {
	var props *com
	if dev.call(4, 0, uintptr(unsafe.Pointer(&props))) != nil || props == nil {
		return ""
	}
	defer props.release()
	var v struct {
		vt   uint16
		_    [6]byte
		text *uint16
		_    uint64
	}
	if props.call(5, uintptr(unsafe.Pointer(&friendlyName)), uintptr(unsafe.Pointer(&v))) != nil {
		return ""
	}
	defer propVariantClear.Call(uintptr(unsafe.Pointer(&v)))
	if v.vt != 31 || v.text == nil {
		return ""
	}
	return syscall.UTF16ToString(unsafe.Slice(v.text, wlen(v.text)+1))
}
