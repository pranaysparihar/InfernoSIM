package infralab

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"infernosim/pkg/networklab"
)

func TestPlanStableAndBudgeted(t *testing.T) {
	a, err := NewPlan("recovery,network,redis,kubernetes", 43, 2)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewPlan("network,redis,kubernetes,recovery", 43, 2)
	if err != nil || !reflect.DeepEqual(a, b) || len(a.Selected) != 2 || len(a.Deferred) != 2 {
		t.Fatalf("unstable plan: %+v %+v", a, b)
	}
	for _, input := range []string{"", "network,network", "../kubernetes", "network,missing"} {
		if _, err := NewPlan(input, 43, 1); err == nil {
			t.Fatalf("accepted %q", input)
		}
	}
	if _, err := NewPlan("redis", 43, 0); err == nil {
		t.Fatal("accepted empty budget")
	}
}

func TestLabScopeAndReports(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "infra")
	p, _ := NewPlan("redis", 1, 1)
	if _, err := Run(t.Context(), p, "", dir); err == nil {
		t.Fatal("executed without explicit checkout")
	}
	p, _ = NewPlan("network", 1, 1)
	r, err := Run(t.Context(), p, "", dir)
	if err != nil || r.Status != "passed" || len(r.Cases) != 6 {
		t.Fatalf("failed network campaign: %+v %v", r, err)
	}
	for _, name := range []string{"plan.json", "exploration.json", "network/network.json", "infernosim-report.junit.xml", "infernosim-report.sarif", "infernosim-report.html"} {
		if info, err := os.Stat(filepath.Join(dir, name)); err != nil || info.Size() == 0 {
			t.Errorf("missing %s", name)
		}
	}
	if _, err := Verify(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "network/network.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(dir); err == nil {
		t.Fatal("accepted modified evidence")
	}
	if _, err := Run(t.Context(), p, "", dir); err == nil {
		t.Fatal("overwrote campaign")
	}
}

func TestNoSuccessWithoutProof(t *testing.T) {
	for _, lab := range []string{"recovery", "redis", "network", "kubernetes"} {
		p, _ := NewPlan(lab, 43, 1)
		r := Report{Plan: p, Cases: p.Cases()}
		checkLab(&r, lab, t.TempDir(), nil)
		for _, c := range r.Cases {
			if c.Status != "invalid" {
				t.Fatalf("%s passed without evidence", c.ID)
			}
		}
	}
}

func TestFailedControlDoesNotInvalidateSiblings(t *testing.T) {
	p, _ := NewPlan("network", 43, 1)
	dir := t.TempDir()
	r := Report{Plan: p, Cases: p.Cases()}
	proof := networklab.Run(t.Context())
	proof.Status = "failed"
	proof.Cases[0].Status = "failed"
	if err := writeJSON(filepath.Join(dir, "network"), "network.json", proof); err != nil {
		t.Fatal(err)
	}
	checkLab(&r, "network", dir, nil)
	for i, c := range r.Cases {
		if c.Status != proof.Cases[i].Status {
			t.Fatalf("wrong sibling result: %+v", c)
		}
	}
}
