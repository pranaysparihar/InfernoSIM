package infralab

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func validKubeProof() kubeProof {
	pod := func(n, revision int) podProof {
		return podProof{
			Pod: fmt.Sprintf("simulator-%d", n), UID: fmt.Sprintf("f2a1b5e8-9374-4fa0-adc6-%012d", n),
			IP: fmt.Sprintf("10.244.0.%d", n), Image: "sha256:" + strings.Repeat("a", 64),
			Revision: revision, Started: time.Unix(int64(n), 0).UTC(), Hash: strings.Repeat("b", 64),
		}
	}
	zero := 0
	return kubeProof{
		Status: "passed", Image: "<untrusted-image>", Incident: strings.Repeat("c", 64), Baseline: pod(1, 1),
		Cases: []kubeControl{
			{ID: "pod-replacement", Status: "passed", After: pod(2, 1)},
			{ID: "rolling-update", Status: "passed", After: pod(3, 2), Ready: 2, Rollout: "passed"},
			{ID: "service-disruption", Status: "passed", After: pod(3, 2), Endpoints: &zero, Direct: "passed", Disruption: "unavailable"},
		},
	}
}

func TestKubernetesObservations(t *testing.T) {
	data, err := json.Marshal(validKubeProof())
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{
		"pod-replacement": "new pod", "kubernetes/rolling-update": "revision 1 to 2", "service-disruption": "no ready endpoints",
	} {
		got, err := kubernetesObservation(data, id)
		if err != nil || !strings.Contains(got, want) || strings.Contains(got, "untrusted") {
			t.Fatalf("%s: %q %v", id, got, err)
		}
	}
	if _, err := kubernetesObservation(data, "unknown"); err == nil {
		t.Fatal("accepted unknown case")
	}
}

func TestKubernetesTamperedObservations(t *testing.T) {
	for name, edit := range map[string]func(*kubeProof){
		"invalid":            func(p *kubeProof) { p.Status = "invalid" },
		"missing":            func(p *kubeProof) { p.Cases = p.Cases[:2] },
		"duplicate":          func(p *kubeProof) { p.Cases[1].ID = p.Cases[0].ID },
		"reused UID":         func(p *kubeProof) { p.Cases[0].After.UID = p.Baseline.UID },
		"same start":         func(p *kubeProof) { p.Cases[0].After.Started = p.Baseline.Started },
		"proof changed":      func(p *kubeProof) { p.Cases[1].After.Hash = strings.Repeat("f", 64) },
		"image changed":      func(p *kubeProof) { p.Cases[0].After.Image = "another" },
		"same revision":      func(p *kubeProof) { p.Cases[1].After.Revision = 1 },
		"no overlap":         func(p *kubeProof) { p.Cases[1].Ready = 1 },
		"rollout failed":     func(p *kubeProof) { p.Cases[1].Rollout = "failed" },
		"missing count":      func(p *kubeProof) { p.Cases[2].Endpoints = nil },
		"ready endpoint":     func(p *kubeProof) { *p.Cases[2].Endpoints = 1 },
		"pod failed":         func(p *kubeProof) { p.Cases[2].Direct = "failed" },
		"no disruption":      func(p *kubeProof) { p.Cases[2].Disruption = "passed" },
		"replaced on repair": func(p *kubeProof) { p.Cases[2].After = p.Baseline },
	} {
		t.Run(name, func(t *testing.T) {
			proof := validKubeProof()
			edit(&proof)
			data, err := json.Marshal(proof)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := kubernetesObservation(data, "service-disruption"); err == nil || got != "" {
				t.Fatal("accepted tampered observations")
			}
		})
	}
}
