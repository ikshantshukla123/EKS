package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// warm returns a mux whose pod has finished its readiness warm-up window.
func warm() *http.ServeMux {
	healthy.Store(true)
	return newMux(time.Now().Add(-10 * time.Second))
}

func get(t *testing.T, mux *http.ServeMux, path string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
	return rr
}

func TestProbesAndInfo(t *testing.T) {
	mux := warm()

	for path, want := range map[string]int{
		"/":               200,
		"/api/info":       200,
		"/healthz":        200,
		"/ready":          200,
		"/assets/app.css": 200,
		"/assets/app.js":  200,
		"/nope":           404,
	} {
		if got := get(t, mux, path).Code; got != want {
			t.Errorf("%s: got %d want %d", path, got, want)
		}
	}
}

func TestReadinessGate(t *testing.T) {
	// A pod that just started must fail readiness, so the ALB does not send it
	// traffic before it can serve.
	cold := newMux(time.Now())
	if got := get(t, cold, "/ready").Code; got != 503 {
		t.Errorf("cold pod /ready: got %d want 503", got)
	}

	t.Setenv("BREAK_READINESS", "true")
	if got := get(t, warm(), "/ready").Code; got != 503 {
		t.Errorf("BREAK_READINESS=true /ready: got %d want 503", got)
	}
}

func TestLivenessBreaksAfterCrash(t *testing.T) {
	mux := warm()
	if got := get(t, mux, "/crash").Code; got != 200 {
		t.Fatalf("/crash: got %d", got)
	}
	if got := get(t, mux, "/healthz").Code; got != 500 {
		t.Errorf("after /crash, /healthz: got %d want 500", got)
	}
	// Readiness is deliberately independent of liveness: the pod keeps
	// reporting ready while the kubelet decides to restart it.
	if got := get(t, mux, "/ready").Code; got != 200 {
		t.Errorf("after /crash, /ready: got %d want 200", got)
	}
}

func TestDashboardIsSelfContained(t *testing.T) {
	body := get(t, warm(), "/").Body.String()
	if !strings.Contains(body, "<title>") {
		t.Fatal("dashboard did not render")
	}
	// A CDN reference would make the board fail on a cluster without egress.
	for _, bad := range []string{"https://", "http://cdn", "//unpkg", "//cdnjs"} {
		if strings.Contains(body, bad) {
			t.Errorf("dashboard references external origin %q", bad)
		}
	}
}

func TestClusterEndpointDegradesGracefully(t *testing.T) {
	// Outside a cluster there are no service-account credentials; the endpoint
	// must still answer so the board can explain itself.
	rr := get(t, warm(), "/api/cluster")
	if rr.Code != 200 {
		t.Fatalf("/api/cluster: got %d", rr.Code)
	}
	var s Snapshot
	if err := json.Unmarshal(rr.Body.Bytes(), &s); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if s.Available {
		t.Error("expected available=false without in-cluster credentials")
	}
}

func TestInfoIdentifiesThePod(t *testing.T) {
	var got map[string]any
	if err := json.Unmarshal(get(t, warm(), "/api/info").Body.Bytes(), &got); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	for _, k := range []string{"service", "version", "pod", "uptime"} {
		if _, ok := got[k]; !ok {
			t.Errorf("/api/info missing %q", k)
		}
	}
}

func TestCPUParsing(t *testing.T) {
	// metrics-server reports nanocores; the HPA and kubectl speak millicores.
	for in, want := range map[string]int{
		"243000000n": 243,
		"1500000u":   1500,
		"250m":       250,
		"2":          2000,
		"":           0,
	} {
		if got := cpuToMilli(in); got != want {
			t.Errorf("cpuToMilli(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestMemoryParsing(t *testing.T) {
	for in, want := range map[string]int{"11264Ki": 11, "64Mi": 64, "1Gi": 1024} {
		if got := memToMiB(in); got != want {
			t.Errorf("memToMiB(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestVersionFromImage(t *testing.T) {
	for in, want := range map[string]string{
		"1234.dkr.ecr.ap-south-1.amazonaws.com/eks-demo/orders-api:v2": "v2",
		"orders-api:latest": "latest",
		"orders-api":        "orders-api",
		// A registry port must not be mistaken for a tag.
		"registry:5000/orders-api": "registry:5000/orders-api",
	} {
		if got := versionFromImage(in); got != want {
			t.Errorf("versionFromImage(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStopAlsoEndsCoordination(t *testing.T) {
	// A stop request reaches one arbitrary pod through the ALB, usually not the
	// coordinator. If stopping only cleared the burn deadline and left this pod
	// coordinating, its next fan-out would re-enroll every pod that had just
	// been told to stop - so the load would appear to ignore the stop button.
	b := &burner{}
	b.set(5 * time.Minute)
	b.mu.Lock()
	b.coordEnd = time.Now().Add(5 * time.Minute)
	b.mu.Unlock()

	b.stopLocal()

	if b.active() {
		t.Error("burn deadline should be cleared")
	}
	b.mu.Lock()
	coordinating := time.Now().Before(b.coordEnd)
	b.mu.Unlock()
	if coordinating {
		t.Error("pod must stand down as coordinator, or it re-enrolls its peers")
	}
}

func TestBurnerExpires(t *testing.T) {
	b := &burner{}
	if b.active() {
		t.Error("a fresh burner must be idle")
	}
	b.set(50 * time.Millisecond)
	if !b.active() {
		t.Error("burner should be active right after set")
	}
	time.Sleep(70 * time.Millisecond)
	if b.active() {
		t.Error("burn must expire on its own so load cannot be left pinned on")
	}
}
