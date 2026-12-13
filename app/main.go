// orders-api - the microservice deployed on Amazon EKS for this demo.
//
// It serves two things from one binary:
//
//  1. the service itself, with the probe endpoints Kubernetes needs, and
//  2. a live operations dashboard at "/" that reads cluster state through the
//     Kubernetes API, so self-healing, autoscaling and rolling updates can be
//     watched as they happen instead of being inferred from kubectl output.
//
// Routes
//
//	GET  /                     dashboard (embedded HTML/CSS/JS, no CDN)
//	GET  /api/info             identity of the pod that served the request
//	GET  /api/cluster          pods, nodes, deployment, HPA snapshot
//	POST /api/load/start       drive CPU on every pod -> triggers the HPA
//	POST /api/load/stop        stop the load test
//	POST /api/demo/restart     break liveness on one pod -> kubelet restarts it
//	GET  /healthz              liveness probe
//	GET  /ready                readiness probe
//	GET  /cpu                  burn ~50ms of CPU (for external load generators)
//	GET  /crash                break this pod's own liveness probe
//	POST /internal/burn        pod-to-pod: burn CPU for N seconds
//	POST /internal/crash       pod-to-pod: break liveness
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"log"
	"math/rand"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"
)

// version is injected at build time: -ldflags "-X main.version=v2"
var version = "dev"

var (
	healthy  atomic.Bool
	load     = &burner{}
	kube     *kubeClient
	appName  = envOr("APP_NAME", "orders-api")
	podName  = envOr("POD_NAME", hostname())
	podIP    = os.Getenv("POD_IP")
	nodeName = os.Getenv("NODE_NAME")
	// demoMode gates the endpoints that deliberately damage the pod. It is on
	// for the demo; a production build would ship with DEMO_MODE=false.
	demoMode = envOr("DEMO_MODE", "true") == "true"
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func hostname() string { h, _ := os.Hostname(); return h }

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func newMux(start time.Time) *http.ServeMux {
	mux := http.NewServeMux()
	mountUI(mux)

	// --- identity -----------------------------------------------------------
	// Hitting this repeatedly through the ALB shows requests landing on
	// different pods, which is the load-balancing evidence.
	mux.HandleFunc("/api/info", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"service": appName,
			"version": version,
			"pod":     podName,
			"node":    nodeName,
			"uptime":  time.Since(start).Round(time.Second).String(),
			"ready":   isReady(start),
			"healthy": healthy.Load(),
			"load":    load.active(),
		})
	})

	// --- probes --------------------------------------------------------------
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			http.Error(w, "unhealthy", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})

	mux.HandleFunc("/ready", func(w http.ResponseWriter, r *http.Request) {
		if !isReady(start) {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ready"))
	})

	// --- cluster state --------------------------------------------------------
	mux.HandleFunc("/api/cluster", func(w http.ResponseWriter, r *http.Request) {
		if kube == nil {
			writeJSON(w, http.StatusOK, Snapshot{
				Available: false,
				Note:      "not running in a Kubernetes cluster",
			})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
		defer cancel()
		snap := kube.snapshot(ctx, podName, appName)
		snap.LoadActive = load.active()
		snap.LoadSecsETA = load.etaSeconds()
		writeJSON(w, http.StatusOK, snap)
	})

	// --- load test ------------------------------------------------------------
	mux.HandleFunc("/api/load/start", func(w http.ResponseWriter, r *http.Request) {
		if !demoMode {
			http.Error(w, "demo mode disabled", http.StatusForbidden)
			return
		}
		secs := 180
		if v, err := strconv.Atoi(r.URL.Query().Get("seconds")); err == nil && v > 0 && v <= 900 {
			secs = v
		}
		load.startCoordinating(kube, podIP, time.Duration(secs)*time.Second)
		log.Printf("load test started for %ds, coordinated by %s", secs, podName)
		writeJSON(w, http.StatusOK, map[string]any{
			"started": true, "seconds": secs, "coordinator": podName,
		})
	})

	mux.HandleFunc("/api/load/stop", func(w http.ResponseWriter, r *http.Request) {
		load.stopAll(kube, podIP)
		log.Printf("load test stopped by request to %s", podName)
		writeJSON(w, http.StatusOK, map[string]any{"stopped": true})
	})

	// --- self-healing demo ------------------------------------------------------
	// Picks a pod (preferring one that is not serving this request, so the
	// dashboard stays up) and breaks its liveness probe. The kubelet notices
	// after failureThreshold consecutive failures and restarts the container.
	mux.HandleFunc("/api/demo/restart", func(w http.ResponseWriter, r *http.Request) {
		if !demoMode {
			http.Error(w, "demo mode disabled", http.StatusForbidden)
			return
		}
		target, ip := pickVictim(r.Context())
		if ip == "" {
			healthy.Store(false)
			writeJSON(w, http.StatusOK, map[string]any{"target": podName, "note": "broke own liveness probe"})
			return
		}
		req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, "http://"+ip+":8080/internal/crash", nil)
		resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
		if err != nil {
			http.Error(w, "could not reach "+target+": "+err.Error(), http.StatusBadGateway)
			return
		}
		resp.Body.Close()
		log.Printf("broke liveness on %s", target)
		writeJSON(w, http.StatusOK, map[string]any{"target": target})
	})

	// --- pod-to-pod ---------------------------------------------------------------
	mux.HandleFunc("/internal/burn", func(w http.ResponseWriter, r *http.Request) {
		secs, _ := strconv.Atoi(r.URL.Query().Get("seconds"))
		if secs <= 0 {
			// Also stands this pod down as coordinator - see burner.stopLocal.
			load.stopLocal()
		} else {
			load.set(time.Duration(secs) * time.Second)
		}
		_, _ = w.Write([]byte("ok"))
	})

	mux.HandleFunc("/internal/crash", func(w http.ResponseWriter, r *http.Request) {
		healthy.Store(false)
		log.Println("liveness broken on request; kubelet will restart this container")
		_, _ = w.Write([]byte("ok"))
	})

	// --- kept for the shell-script demos -------------------------------------------
	mux.HandleFunc("/cpu", func(w http.ResponseWriter, r *http.Request) {
		deadline := time.Now().Add(50 * time.Millisecond)
		sum := sha256.Sum256([]byte("load"))
		for time.Now().Before(deadline) {
			sum = sha256.Sum256(sum[:])
		}
		_, _ = w.Write([]byte("burned cpu\n"))
	})

	mux.HandleFunc("/crash", func(w http.ResponseWriter, r *http.Request) {
		healthy.Store(false)
		log.Println("crash requested: liveness will now fail")
		_, _ = w.Write([]byte("app marked unhealthy; kubelet will restart it\n"))
	})

	return mux
}

// isReady gates traffic: false during warm-up, or whenever BREAK_READINESS is
// set - which is how the "bad release" in the rollout demo is simulated.
func isReady(start time.Time) bool {
	if os.Getenv("BREAK_READINESS") == "true" {
		return false
	}
	return time.Since(start) >= 3*time.Second
}

// pickVictim chooses a ready sibling pod to damage, falling back to any pod.
func pickVictim(ctx context.Context) (name, ip string) {
	if kube == nil {
		return "", ""
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var others [][2]string
	for _, p := range kube.snapshot(ctx, podName, appName).Pods {
		if p.IP == "" || p.Deleting || !p.Ready || p.Self {
			continue
		}
		others = append(others, [2]string{p.Name, p.IP})
	}
	if len(others) == 0 {
		return "", ""
	}
	v := others[rand.Intn(len(others))]
	return v[0], v[1]
}

func main() {
	healthy.Store(true)
	start := time.Now()
	kube = newKubeClient()
	if kube == nil {
		log.Println("no in-cluster credentials: dashboard will run without cluster data")
	}
	load.ensureRunning()

	srv := &http.Server{Addr: ":8080", Handler: newMux(start), ReadHeaderTimeout: 5 * time.Second}

	go func() {
		log.Printf("%s %s listening on :8080 (pod=%s node=%s)", appName, version, podName, nodeName)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	// Graceful shutdown so rolling updates don't drop in-flight requests.
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	<-stop
	log.Println("SIGTERM received, draining...")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}
