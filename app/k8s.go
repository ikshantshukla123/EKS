// Minimal, dependency-free Kubernetes API client.
//
// Instead of pulling in client-go (~40 MB of deps), the service talks to the
// in-cluster API server directly over HTTPS using the projected service-account
// credentials that the kubelet mounts into every pod:
//
//	/var/run/secrets/kubernetes.io/serviceaccount/token      -> Bearer token
//	/var/run/secrets/kubernetes.io/serviceaccount/ca.crt      -> CA to trust
//	/var/run/secrets/kubernetes.io/serviceaccount/namespace   -> own namespace
//
// What it is allowed to read is controlled by the Role/ClusterRole bound to the
// orders-api service account (see k8s/06-rbac.yaml) - read-only on pods,
// deployments, HPAs, nodes and pod metrics. This is what makes the dashboard a
// live view of the cluster rather than a mock.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const saDir = "/var/run/secrets/kubernetes.io/serviceaccount"

type kubeClient struct {
	host      string
	token     string
	namespace string
	http      *http.Client
}

// newKubeClient returns nil when the process is not running inside a cluster
// (e.g. `go run ./app` on a laptop). Callers must handle nil - the dashboard
// then renders in "standalone" mode instead of failing.
func newKubeClient() *kubeClient {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil
	}
	token, err := os.ReadFile(saDir + "/token")
	if err != nil {
		return nil
	}
	ca, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil
	}
	ns, _ := os.ReadFile(saDir + "/namespace")

	return &kubeClient{
		host:      "https://" + host + ":" + port,
		token:     strings.TrimSpace(string(token)),
		namespace: strings.TrimSpace(string(ns)),
		http: &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			},
		},
	}
}

func (k *kubeClient) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.host+path, nil)
	if err != nil {
		return err
	}
	// The token is re-read per request: projected service-account tokens are
	// short-lived and the kubelet rotates the file in place.
	if tok, err := os.ReadFile(saDir + "/token"); err == nil {
		k.token = strings.TrimSpace(string(tok))
	}
	req.Header.Set("Authorization", "Bearer "+k.token)
	req.Header.Set("Accept", "application/json")

	resp, err := k.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", path, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// ---------------------------------------------------------------------------
// Wire types: only the fields the dashboard actually renders.
// ---------------------------------------------------------------------------

type podList struct {
	Items []struct {
		Metadata struct {
			Name              string            `json:"name"`
			CreationTimestamp time.Time         `json:"creationTimestamp"`
			DeletionTimestamp *time.Time        `json:"deletionTimestamp"`
			Labels            map[string]string `json:"labels"`
		} `json:"metadata"`
		Spec struct {
			NodeName   string `json:"nodeName"`
			Containers []struct {
				Image string `json:"image"`
			} `json:"containers"`
		} `json:"spec"`
		Status struct {
			Phase      string `json:"phase"`
			PodIP      string `json:"podIP"`
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
			ContainerStatuses []struct {
				Ready        bool `json:"ready"`
				RestartCount int  `json:"restartCount"`
				State        map[string]struct {
					Reason string `json:"reason"`
				} `json:"state"`
				LastState map[string]struct {
					Reason   string `json:"reason"`
					ExitCode int    `json:"exitCode"`
				} `json:"lastState"`
			} `json:"containerStatuses"`
		} `json:"status"`
	} `json:"items"`
}

type deploymentObj struct {
	Metadata struct {
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		Replicas int `json:"replicas"`
		Strategy struct {
			Type          string `json:"type"`
			RollingUpdate struct {
				MaxSurge       any `json:"maxSurge"`
				MaxUnavailable any `json:"maxUnavailable"`
			} `json:"rollingUpdate"`
		} `json:"strategy"`
	} `json:"spec"`
	Status struct {
		Replicas          int `json:"replicas"`
		ReadyReplicas     int `json:"readyReplicas"`
		UpdatedReplicas   int `json:"updatedReplicas"`
		AvailableReplicas int `json:"availableReplicas"`
	} `json:"status"`
}

type hpaObj struct {
	Spec struct {
		MinReplicas int `json:"minReplicas"`
		MaxReplicas int `json:"maxReplicas"`
		Metrics     []struct {
			Resource struct {
				Name   string `json:"name"`
				Target struct {
					AverageUtilization int `json:"averageUtilization"`
				} `json:"target"`
			} `json:"resource"`
		} `json:"metrics"`
	} `json:"spec"`
	Status struct {
		CurrentReplicas int `json:"currentReplicas"`
		DesiredReplicas int `json:"desiredReplicas"`
		CurrentMetrics  []struct {
			Resource struct {
				Current struct {
					AverageUtilization int `json:"averageUtilization"`
				} `json:"current"`
			} `json:"resource"`
		} `json:"currentMetrics"`
		Conditions []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"conditions"`
	} `json:"status"`
}

type nodeList struct {
	Items []struct {
		Metadata struct {
			Name   string            `json:"name"`
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
		Status struct {
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		} `json:"status"`
	} `json:"items"`
}

type podMetricsList struct {
	Items []struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Containers []struct {
			Usage struct {
				CPU    string `json:"cpu"`
				Memory string `json:"memory"`
			} `json:"usage"`
		} `json:"containers"`
	} `json:"items"`
}

// ---------------------------------------------------------------------------
// Snapshot: the single payload the browser polls.
// ---------------------------------------------------------------------------

// PodView is one pod as the dashboard shows it.
type PodView struct {
	Name     string `json:"name"`
	Node     string `json:"node"`
	Zone     string `json:"zone"`
	Phase    string `json:"phase"`
	Ready    bool   `json:"ready"`
	Restarts int    `json:"restarts"`
	Reason   string `json:"reason"`
	Version  string `json:"version"`
	AgeSec   int    `json:"ageSec"`
	CPUMilli int    `json:"cpuMilli"`
	MemMiB   int    `json:"memMiB"`
	IP       string `json:"ip"`
	Self     bool   `json:"self"`
	Deleting bool   `json:"deleting"`
}

// NodeView is one worker node, used to show AZ spread.
type NodeView struct {
	Name     string `json:"name"`
	Zone     string `json:"zone"`
	Instance string `json:"instance"`
	Ready    bool   `json:"ready"`
	Pods     int    `json:"pods"`
}

// Snapshot is the whole cluster state the board renders.
type Snapshot struct {
	Available bool       `json:"available"`
	Note      string     `json:"note,omitempty"`
	Namespace string     `json:"namespace"`
	Pods      []PodView  `json:"pods"`
	Nodes     []NodeView `json:"nodes"`

	Deployment struct {
		Desired        int    `json:"desired"`
		Replicas       int    `json:"replicas"`
		Ready          int    `json:"ready"`
		Updated        int    `json:"updated"`
		Available      int    `json:"available"`
		Revision       string `json:"revision"`
		ChangeCause    string `json:"changeCause"`
		Strategy       string `json:"strategy"`
		MaxSurge       string `json:"maxSurge"`
		MaxUnavailable string `json:"maxUnavailable"`
	} `json:"deployment"`

	HPA struct {
		Present     bool   `json:"present"`
		Min         int    `json:"min"`
		Max         int    `json:"max"`
		Target      int    `json:"target"`
		Current     int    `json:"current"`
		CurrentReps int    `json:"currentReplicas"`
		DesiredReps int    `json:"desiredReplicas"`
		Reason      string `json:"reason"`
		HasMetrics  bool   `json:"hasMetrics"`
	} `json:"hpa"`

	LoadActive  bool `json:"loadActive"`
	LoadSecsETA int  `json:"loadSecsEta"`
}

func cpuToMilli(s string) int {
	switch {
	case s == "":
		return 0
	case strings.HasSuffix(s, "n"): // nanocores - what metrics-server returns
		v, _ := strconv.ParseInt(strings.TrimSuffix(s, "n"), 10, 64)
		return int(v / 1_000_000)
	case strings.HasSuffix(s, "u"): // microcores
		v, _ := strconv.ParseInt(strings.TrimSuffix(s, "u"), 10, 64)
		return int(v / 1_000)
	case strings.HasSuffix(s, "m"):
		v, _ := strconv.ParseInt(strings.TrimSuffix(s, "m"), 10, 64)
		return int(v)
	default:
		v, _ := strconv.ParseFloat(s, 64)
		return int(v * 1000)
	}
}

func memToMiB(s string) int {
	for suffix, mult := range map[string]int64{"Ki": 1024, "Mi": 1024 * 1024, "Gi": 1024 * 1024 * 1024} {
		if strings.HasSuffix(s, suffix) {
			v, _ := strconv.ParseInt(strings.TrimSuffix(s, suffix), 10, 64)
			return int(v * mult / (1024 * 1024))
		}
	}
	v, _ := strconv.ParseInt(s, 10, 64)
	return int(v / (1024 * 1024))
}

// versionFromImage turns ".../orders-api:v2" into "v2".
func versionFromImage(img string) string {
	if i := strings.LastIndex(img, ":"); i >= 0 && !strings.Contains(img[i:], "/") {
		return img[i+1:]
	}
	return img
}

// snapshot fans the five API calls out in parallel so the dashboard stays
// responsive at a 2-second poll interval.
func (k *kubeClient) snapshot(ctx context.Context, selfPod, appName string) Snapshot {
	var s Snapshot
	s.Namespace = k.namespace
	s.Available = true

	var (
		pods    podList
		dep     deploymentObj
		hpa     hpaObj
		nodes   nodeList
		metrics podMetricsList

		podsErr, depErr, hpaErr error
		wg                      sync.WaitGroup
	)
	ns := k.namespace

	run := func(fn func()) { wg.Add(1); go func() { defer wg.Done(); fn() }() }
	run(func() {
		podsErr = k.get(ctx, "/api/v1/namespaces/"+ns+"/pods?labelSelector=app%3D"+appName, &pods)
	})
	run(func() {
		depErr = k.get(ctx, "/apis/apps/v1/namespaces/"+ns+"/deployments/"+appName, &dep)
	})
	run(func() {
		hpaErr = k.get(ctx, "/apis/autoscaling/v2/namespaces/"+ns+"/horizontalpodautoscalers/"+appName, &hpa)
	})
	// Nodes and metrics are best-effort: the board degrades gracefully if the
	// metrics API is not ready yet or node read is not permitted.
	run(func() { _ = k.get(ctx, "/api/v1/nodes", &nodes) })
	run(func() {
		_ = k.get(ctx, "/apis/metrics.k8s.io/v1beta1/namespaces/"+ns+"/pods", &metrics)
	})
	wg.Wait()

	if podsErr != nil {
		s.Available = false
		s.Note = podsErr.Error()
		return s
	}

	zoneOf := map[string]string{}
	instanceOf := map[string]string{}
	for _, n := range nodes.Items {
		zoneOf[n.Metadata.Name] = n.Metadata.Labels["topology.kubernetes.io/zone"]
		instanceOf[n.Metadata.Name] = n.Metadata.Labels["node.kubernetes.io/instance-type"]
	}
	cpuOf, memOf := map[string]int{}, map[string]int{}
	for _, m := range metrics.Items {
		for _, c := range m.Containers {
			cpuOf[m.Metadata.Name] += cpuToMilli(c.Usage.CPU)
			memOf[m.Metadata.Name] += memToMiB(c.Usage.Memory)
		}
	}

	podsPerNode := map[string]int{}
	for _, p := range pods.Items {
		v := PodView{
			Name:     p.Metadata.Name,
			Node:     p.Spec.NodeName,
			Zone:     zoneOf[p.Spec.NodeName],
			Phase:    p.Status.Phase,
			IP:       p.Status.PodIP,
			AgeSec:   int(time.Since(p.Metadata.CreationTimestamp).Seconds()),
			CPUMilli: cpuOf[p.Metadata.Name],
			MemMiB:   memOf[p.Metadata.Name],
			Self:     p.Metadata.Name == selfPod,
			Deleting: p.Metadata.DeletionTimestamp != nil,
		}
		if len(p.Spec.Containers) > 0 {
			v.Version = versionFromImage(p.Spec.Containers[0].Image)
		}
		for _, cs := range p.Status.ContainerStatuses {
			v.Ready = cs.Ready
			v.Restarts += cs.RestartCount
			for state, d := range cs.State {
				if state != "running" && d.Reason != "" {
					v.Reason = d.Reason
				} else if state == "waiting" {
					v.Reason = d.Reason
				}
			}
			if v.Reason == "" {
				for _, d := range cs.LastState {
					if d.Reason != "" {
						v.Reason = "last: " + d.Reason
					}
				}
			}
		}
		// A pod that is Running but not Ready is almost always a failing
		// readiness probe - call that out explicitly, it is the whole point
		// of the "bad release" demo.
		if v.Reason == "" && v.Phase == "Running" && !v.Ready && !v.Deleting {
			v.Reason = "readiness failing"
		}
		if v.Deleting {
			v.Reason = "Terminating"
		}
		podsPerNode[p.Spec.NodeName]++
		s.Pods = append(s.Pods, v)
	}

	for _, n := range nodes.Items {
		// Only worker nodes that can host this app are interesting here.
		nv := NodeView{
			Name:     n.Metadata.Name,
			Zone:     n.Metadata.Labels["topology.kubernetes.io/zone"],
			Instance: n.Metadata.Labels["node.kubernetes.io/instance-type"],
			Pods:     podsPerNode[n.Metadata.Name],
		}
		for _, c := range n.Status.Conditions {
			if c.Type == "Ready" {
				nv.Ready = c.Status == "True"
			}
		}
		s.Nodes = append(s.Nodes, nv)
	}

	if depErr == nil {
		s.Deployment.Desired = dep.Spec.Replicas
		s.Deployment.Replicas = dep.Status.Replicas
		s.Deployment.Ready = dep.Status.ReadyReplicas
		s.Deployment.Updated = dep.Status.UpdatedReplicas
		s.Deployment.Available = dep.Status.AvailableReplicas
		s.Deployment.Revision = dep.Metadata.Annotations["deployment.kubernetes.io/revision"]
		s.Deployment.ChangeCause = dep.Metadata.Annotations["kubernetes.io/change-cause"]
		s.Deployment.Strategy = dep.Spec.Strategy.Type
		s.Deployment.MaxSurge = fmt.Sprint(dep.Spec.Strategy.RollingUpdate.MaxSurge)
		s.Deployment.MaxUnavailable = fmt.Sprint(dep.Spec.Strategy.RollingUpdate.MaxUnavailable)
	}

	if hpaErr == nil {
		s.HPA.Present = true
		s.HPA.Min = hpa.Spec.MinReplicas
		s.HPA.Max = hpa.Spec.MaxReplicas
		if len(hpa.Spec.Metrics) > 0 {
			s.HPA.Target = hpa.Spec.Metrics[0].Resource.Target.AverageUtilization
		}
		s.HPA.CurrentReps = hpa.Status.CurrentReplicas
		s.HPA.DesiredReps = hpa.Status.DesiredReplicas
		if len(hpa.Status.CurrentMetrics) > 0 {
			s.HPA.Current = hpa.Status.CurrentMetrics[0].Resource.Current.AverageUtilization
			s.HPA.HasMetrics = true
		}
		for _, c := range hpa.Status.Conditions {
			if c.Type == "ScalingLimited" && c.Status == "True" {
				s.HPA.Reason = c.Reason
			}
			if c.Type == "AbleToScale" && c.Status == "False" {
				s.HPA.Reason = c.Reason
			}
		}
	}

	return s
}
