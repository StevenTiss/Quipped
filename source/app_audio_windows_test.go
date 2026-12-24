package main

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"
)

func newEnum(t *testing.T) *com {
	runtime.LockOSThread()
	coInitializeEx.Call(0, 0)
	var enum *com
	if r, _, _ := coCreateInstance.Call(uintptr(unsafe.Pointer(&clsidEnumerator)), 0, 5, uintptr(unsafe.Pointer(&iidEnumerator)), uintptr(unsafe.Pointer(&enum))); int32(r) < 0 {
		t.Fatalf("0x%x", r)
	}
	return enum
}

// Checks the hand-written callback object: Windows finishes on its own thread.
func TestActivationCallback(t *testing.T) {
	_, _, err := defaultDevice(newEnum(t), true)
	id := "{E6327CAD-DCEC-4949-AE8A-991E976A796C}" // whatever the default output is
	if err != nil {
		t.Skip("no sound device: ", err)
	}
	for i := 0; i < 50; i++ {
		c, err := activate(context.Background(), id, nil)
		runtime.GC()
		if err != nil {
			if !strings.HasPrefix(err.Error(), "refused") { // an answer still came back
				t.Fatal(i, err)
			}
			continue
		}
		var channels *waveFormat
		if err := c.call(8, uintptr(unsafe.Pointer(&channels))); err != nil || channels.channels == 0 {
			t.Fatal("not an audio client", err)
		}
		c.release()
		runtime.GC()
	}
}

func TestLoopbackLayout(t *testing.T) {
	if unsafe.Sizeof(blobVariant{}) != 24 || unsafe.Offsetof(blobVariant{}.data) != 16 || unsafe.Sizeof(loopbackParams{}) != 12 {
		t.Fatal("structures don't match Windows'")
	}
}

// Set QUIPPED_PLAY to a command that plays sound for a few seconds.
func TestFindsPrograms(t *testing.T) {
	play := os.Getenv("QUIPPED_PLAY")
	if play == "" {
		t.Skip()
	}
	enum := newEnum(t)
	cmd := exec.Command(play)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	time.Sleep(3 * time.Second)
	pids, err := soundPIDs(enum)
	t.Log(pids, err, "player", cmd.Process.Pid)
	for p := range pids {
		t.Log(p, programName(p))
	}
	if !pids[cmd.Process.Pid] {
		t.Error("player not found")
	}
	set := &SourceSet{}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	captureApps(ctx, set, 5)
	t.Log("sources", len(set.list), "problem:", splitText())
}
