//go:build !windows

package main

// Stand-ins so the buffer, sync and saving code can be tested off Windows:
// a white flash and a beep happen together at every whole second of the clock.

import (
	"context"
	"fmt"
	"math"
	"os/exec"
	"time"
)

const downloadFilter = ",format=yuv420p"

var t0 = time.Now()

func now() float64                 { return time.Since(t0).Seconds() + 1000 }
func ownTree(cmd *exec.Cmd) func() { return func() {} }
func encoderChosen(p pipeline)     {}
func hide(cmd *exec.Cmd)           {}

func captureSource(c Config) string {
	// RTCTIME-based: flashes for the first 0.1 s of each wall-clock second.
	return fmt.Sprintf("color=black:s=320x180:r=%d,realtime,drawbox=c=white:t=fill:enable='lt(mod(time(0),1),0.1)'", c.FPS)
}

func captureAudio(ctx context.Context, r *AudioRing, sys bool, device string) {
	const n = 480
	next := now()
	for ctx.Err() == nil {
		s := make([]int16, n*2)
		for i := 0; i < n; i++ {
			clock := next + float64(i)/rate
			wall := float64(t0.UnixNano())/1e9 + clock - 1000
			if math.Mod(wall, 1) < 0.1 {
				v := int16(12000 * math.Sin(2*math.Pi*1000*clock))
				s[i*2], s[i*2+1] = v, v
			}
		}
		for now() < next+float64(n)/rate {
			time.Sleep(time.Millisecond)
		}
		r.write(next, s)
		next += float64(n) / rate
	}
}

func captureApps(ctx context.Context, set *SourceSet, seconds int) {
	for i, name := range []string{"Test Game", "Discord", "Quiet App"} {
		ring := newAudioRing(seconds)
		set.add(name, i+1, ring)
		go func(i int) {
			next := now()
			for ctx.Err() == nil {
				s := make([]int16, 960)
				for k := 0; k < 480 && i < 2; k++ {
					v := int16(6000 * math.Sin(2*math.Pi*float64(300+i*1200)*(next+float64(k)/rate)))
					s[k*2], s[k*2+1] = v, v
				}
				for now() < next+0.01 {
					time.Sleep(time.Millisecond)
				}
				ring.write(next, s)
				next += 0.01
			}
		}(i)
	}
	<-ctx.Done()
}

func main() {}
