// Load generator used to drive the Horizontal Pod Autoscaler from the dashboard.
//
// The problem with generating load from the browser is that the ALB spreads
// requests unevenly, and pods created *later* by the HPA get no load at all -
// so utilisation sags and the autoscaler oscillates.
//
// Instead, whichever pod receives /api/load/start becomes the coordinator: it
// lists its sibling pods through the Kubernetes API (same read-only service
// account the dashboard uses) and tells each one directly, pod IP to pod IP, to
// start burning CPU. It then re-fans-out every few seconds, so pods the HPA
// adds mid-test are enrolled too. Load stops by expiry, so a lost coordinator
// can never leave the cluster pinned.
// test commit
package main

import (
	"context"
	"crypto/sha256"
	"net/http"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// burnWorkers is per pod. With requests=100m / limits=250m, two hashing
// goroutines saturate the limit, which puts CPU utilisation far above the 50%
// HPA target and makes scale-up unambiguous on screen.
const burnWorkers = 2

type burner struct {
	mu       sync.Mutex
	until    time.Time // wall-clock deadline; zero means idle
	running  atomic.Bool
	coordEnd time.Time // this pod is also re-enrolling peers until here
}

// set schedules CPU burning for d. d <= 0 stops immediately.
func (b *burner) set(d time.Duration) {
	b.mu.Lock()
	if d <= 0 {
		b.until = time.Time{}
	} else {
		b.until = time.Now().Add(d)
	}
	b.mu.Unlock()
	b.ensureRunning()
}

func (b *burner) deadline() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.until
}

func (b *burner) active() bool { return time.Now().Before(b.deadline()) }

func (b *burner) etaSeconds() int {
	d := time.Until(b.deadline())
	if d < 0 {
		return 0
	}
	return int(d.Seconds())
}

// ensureRunning starts the worker pool once; workers idle cheaply between tests.
func (b *burner) ensureRunning() {
	if !b.running.CompareAndSwap(false, true) {
		return
	}
	for i := 0; i < burnWorkers; i++ {
		go func() {
			sum := sha256.Sum256([]byte("load"))
			for {
				if !b.active() {
					time.Sleep(200 * time.Millisecond)
					continue
				}
				// Hash in bursts, then re-check the deadline. Gosched keeps the
				// HTTP handlers responsive while the CPU limit is saturated.
				for i := 0; i < 20000; i++ {
					sum = sha256.Sum256(sum[:])
				}
				runtime.Gosched()
			}
		}()
	}
}

// fanOut tells every sibling pod to burn for d. Returns how many accepted.
func fanOut(ctx context.Context, k *kubeClient, selfIP string, d time.Duration) int {
	if k == nil {
		return 0
	}
	snap := k.snapshot(ctx, "", appName)
	secs := strconv.Itoa(int(d.Seconds()))

	client := &http.Client{Timeout: 3 * time.Second}
	var wg sync.WaitGroup
	var ok int64
	for _, p := range snap.Pods {
		if p.IP == "" || p.IP == selfIP || p.Deleting {
			continue
		}
		wg.Add(1)
		go func(ip string) {
			defer wg.Done()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost,
				"http://"+ip+":8080/internal/burn?seconds="+secs, nil)
			if err != nil {
				return
			}
			resp, err := client.Do(req)
			if err != nil {
				return
			}
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				atomic.AddInt64(&ok, 1)
			}
		}(p.IP)
	}
	wg.Wait()
	return int(ok)
}

// startCoordinating burns locally, enrolls peers, then keeps re-enrolling every
// 5s so HPA-created pods join the test. Exits when the deadline passes.
func (b *burner) startCoordinating(k *kubeClient, selfIP string, d time.Duration) {
	b.set(d)
	b.mu.Lock()
	b.coordEnd = time.Now().Add(d)
	b.mu.Unlock()

	go func() {
		for {
			b.mu.Lock()
			end := b.coordEnd
			b.mu.Unlock()
			remaining := time.Until(end)
			if remaining <= 0 {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			fanOut(ctx, k, selfIP, remaining)
			cancel()
			time.Sleep(5 * time.Second)
		}
	}()
}

// stopLocal ends both the burn and any coordination this pod is running.
//
// Clearing coordEnd matters as much as clearing the deadline: a stop request
// arrives through the ALB at one arbitrary pod, which is usually NOT the
// coordinator. If the coordinator kept coordinating, its next fan-out - at most
// 5s later - would re-enroll every pod it had just been told to release, and
// the load would appear to ignore the stop.
func (b *burner) stopLocal() {
	b.mu.Lock()
	b.coordEnd = time.Time{}
	b.until = time.Time{}
	b.mu.Unlock()
}

// stopAll clears the local burn and tells peers to stop too. Peers handle
// seconds=0 by calling stopLocal, so whichever pod is coordinating stands down.
func (b *burner) stopAll(k *kubeClient, selfIP string) {
	b.stopLocal()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	fanOut(ctx, k, selfIP, 0)
}
