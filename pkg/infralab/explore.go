// Package infralab plans isolated suites of paired fault controls. The budget
// applies to whole labs, so an unsafe control can never lose its baseline.
package infralab

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"infernosim/pkg/crashrecovery"
	"infernosim/pkg/networklab"
	"infernosim/pkg/reporting"
)

var catalog = map[string][]string{
	"recovery":   {crashrecovery.NoCrash, crashrecovery.BeforeCommit, crashrecovery.AfterCommit, crashrecovery.LostDBResponse, crashrecovery.LostResponse, crashrecovery.EarlyAck},
	"redis":      {"lease-expiry", "stale-cache", "eviction", "connection-loss"},
	"network":    {"latency", "partial-outage", "retry-storm", "circuit-breaker", "response-loss", "bounded-retries"},
	"kubernetes": {"pod-replacement", "rolling-update", "service-disruption"},
}

var scriptNames = map[string]string{
	"recovery":   "crash-recovery-smoke.sh",
	"redis":      "redis-smoke.sh",
	"kubernetes": "kubernetes-smoke.sh",
}

type Plan struct {
	Version  int      `json:"version"`
	Seed     int64    `json:"seed"`
	Budget   int      `json:"budget"`
	Selected []string `json:"selected"`
	Deferred []string `json:"deferred,omitempty"`
}

type Case struct {
	ID          string   `json:"id"`
	Status      string   `json:"status"`
	Evidence    []string `json:"evidence"`
	Reason      string   `json:"reason,omitempty"`
	Observation string   `json:"observation,omitempty"`
	Digests     []string `json:"evidence_sha256,omitempty"`
}

type Report struct {
	Plan   Plan   `json:"plan"`
	Status string `json:"status"`
	Cases  []Case `json:"cases"`
}

// NewPlan uses a stable ordering independent of input order and Go RNG changes.
func NewPlan(labs string, seed int64, budget int) (Plan, error) {
	if budget < 1 || budget > len(catalog) {
		return Plan{}, errors.New("budget must be between 1 and 4 labs")
	}
	selected := strings.Split(labs, ",")
	seen := map[string]bool{}
	rank := map[string]string{}
	for _, id := range selected {
		if _, ok := catalog[id]; !ok || seen[id] {
			return Plan{}, errors.New("choose distinct labs from recovery,redis,network,kubernetes")
		}
		seen[id] = true
		rank[id] = fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("v1/%d/%s", seed, id))))
	}
	sort.Slice(selected, func(i, j int) bool { return rank[selected[i]] < rank[selected[j]] })
	n := min(len(selected), budget)
	return Plan{Version: 1, Seed: seed, Budget: budget, Selected: selected[:n], Deferred: selected[n:]}, nil
}

func (p Plan) Cases() []Case {
	var out []Case
	for _, lab := range p.Selected {
		for _, name := range catalog[lab] {
			paths := []string{lab + "/" + lab + ".json"}
			if lab == "recovery" {
				paths = []string{"recovery/safe-" + name + "/recovery.json", "recovery/unsafe-" + name + "/recovery.json"}
			}
			out = append(out, Case{ID: lab + "/" + name, Status: "pending", Evidence: paths})
		}
	}
	return out
}

func writeJSON(dir, name string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return reporting.WritePrivateFile(filepath.Join(dir, name), append(data, '\n'))
}

// Run executes only fixed scripts from a checkout the operator explicitly
// selected. No file names, commands or arguments come from saved reports.
func Run(ctx context.Context, p Plan, root, dir string) (Report, error) {
	result := Report{Plan: p, Status: "invalid", Cases: p.Cases()}
	if len(result.Cases) == 0 {
		return result, errors.New("empty plan")
	}
	for _, lab := range p.Selected {
		if _, ok := catalog[lab]; !ok {
			return result, errors.New("unknown lab")
		}
		if scriptNames[lab] != "" && root == "" {
			return result, errors.New("supply --lab-root pointing to a trusted InfernoSIM checkout to run Docker labs")
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return result, err
	}
	if err := crashrecovery.ReserveReportDir(dir); err != nil {
		return result, err
	}
	if err := writeJSON(abs, "plan.json", p); err != nil {
		return result, err
	}
	for _, lab := range p.Selected {
		if ctx.Err() != nil {
			break
		}
		fmt.Println("Starting", lab)
		labDir := filepath.Join(abs, lab)
		runErr := runLab(ctx, lab, root, labDir)
		if runErr != nil {
			fmt.Fprintf(os.Stderr, "%s lab: %v\n", lab, runErr)
		}
		checkLab(&result, lab, abs, runErr)
		if err := writeJSON(abs, "exploration.json", result); err != nil {
			return result, err
		}
	}
	result.Status = "passed"
	for i := range result.Cases {
		c := &result.Cases[i]
		if c.Status == "pending" {
			c.Status = "invalid"
			c.Reason = "not executed"
		}
		if c.Status == "invalid" || (c.Status == "failed" && result.Status == "passed") {
			result.Status = c.Status
		}
	}
	if err := writeJSON(abs, "exploration.json", result); err != nil {
		return result, err
	}
	return result, result.writeFormats(abs)
}

func runLab(ctx context.Context, lab, root, dir string) error {
	if lab == "network" {
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
		return networklab.Run(ctx).Write(dir)
	}
	script := scriptNames[lab]
	if script == "" {
		return errors.New("no lab script")
	}
	cmd := exec.CommandContext(ctx, "bash", filepath.Join("scripts", script), dir)
	cmd.Dir = root
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	// Let the shell's EXIT trap tear down its own containers and cluster.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 2 * time.Minute
	return cmd.Run()
}

func readJSON(dir, relative string, v any) error {
	data, err := readEvidence(dir, relative)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

func checkLab(r *Report, lab, dir string, runErr error) {
	var proof struct {
		Status string `json:"status"`
		Cases  []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"cases"`
	}
	var data []byte
	verdicts := map[string]string{}
	if runErr == nil && lab != "recovery" {
		data, runErr = readEvidence(dir, lab+"/"+lab+".json")
		if runErr == nil {
			runErr = json.Unmarshal(data, &proof)
		}
		for _, c := range proof.Cases {
			if _, ok := verdicts[c.ID]; ok {
				runErr = errors.New("duplicate case")
			}
			verdicts[c.ID] = c.Status
		}
		overall := "passed"
		for _, name := range catalog[lab] {
			switch verdicts[name] {
			case "passed":
			case "failed":
				if overall == "passed" {
					overall = "failed"
				}
			case "invalid":
				overall = "invalid"
			default:
				runErr = errors.New("missing case or unrecognized verdict")
			}
		}
		if proof.Status != overall {
			runErr = errors.New("inconsistent aggregate")
		}
		if len(proof.Cases) != len(catalog[lab]) {
			runErr = errors.New("incomplete control set")
		}
	}
	for i := range r.Cases {
		c := &r.Cases[i]
		name, ok := strings.CutPrefix(c.ID, lab+"/")
		if !ok {
			continue
		}
		c.Status = "invalid"
		switch {
		case runErr != nil:
			c.Reason = "lab setup, execution or evidence check failed"
		case lab == "recovery":
			c.Status, c.Reason = checkRecovery(dir, name, c)
			if c.Status == "passed" {
				c.Observation = recoveryObservation(name)
			}
		case verdicts[name] == "failed":
			c.Status, c.Reason = "failed", "control did not satisfy its assertion"
		case verdicts[name] == "passed":
			var err error
			switch lab {
			case "network":
				c.Observation, err = networklab.Observation(data, name)
			case "redis":
				c.Observation, err = redisObservation(data, name)
			case "kubernetes":
				c.Observation, err = kubernetesObservation(data, name)
			}
			if err != nil || c.Observation == "" {
				c.Reason = "control observations do not support the reported outcome"
			} else {
				c.Status = "passed"
				c.Digests = []string{fmt.Sprintf("%x", sha256.Sum256(data))}
			}
		default:
			c.Reason = "missing or inconsistent lab evidence"
		}
	}
}

func checkRecovery(dir, name string, c *Case) (string, string) {
	var firstID string
	for n, mode := range []string{"safe", "unsafe"} {
		var r crashrecovery.Report
		data, err := readEvidence(dir, c.Evidence[n])
		if err != nil || json.Unmarshal(data, &r) != nil || r.Version != 1 || r.Mode != mode || r.Crash != name || r.RunID == "" || r.RunID == firstID || !r.Verified() {
			return "invalid", "missing or inconsistent recovery proof"
		}
		c.Digests = append(c.Digests, fmt.Sprintf("%x", sha256.Sum256(data)))
		firstID = r.RunID
		duplicate := mode == "unsafe" && name != crashrecovery.NoCrash && name != crashrecovery.BeforeCommit
		if mode == "unsafe" && name == crashrecovery.EarlyAck {
			if r.Status != "failed" || r.Failure != "missing_refund" || r.Effects != 0 {
				return "failed", "unsafe control did not expose the missing refund"
			}
		} else if duplicate {
			if r.Status != "failed" || r.Failure != "duplicate_refund" || r.Effects != 2 {
				return "failed", "unsafe control did not expose the duplicate"
			}
		} else if r.Status != "passed" || r.Effects != 1 || r.Failure != "" {
			return "failed", "expected one refund"
		}
	}
	return "passed", ""
}

func (r Report) writeFormats(dir string) error {
	summary := fmt.Sprintf("%s across %d scenario groups in %d labs (%d labs deferred)", r.Status, len(r.Cases), len(r.Plan.Selected), len(r.Plan.Deferred))
	out := reporting.Result{Category: "infra-exploration", Outcome: r.Status, Summary: summary}
	for _, c := range r.Cases {
		detail := c.Observation
		if c.Status != "passed" {
			detail = c.Reason
		}
		lab, name, _ := strings.Cut(c.ID, "/")
		out.Cases = append(out.Cases, reporting.Case{ID: lab, Name: name, Category: lab, Passed: c.Status == "passed", Message: detail})
		if c.Status != "passed" {
			out.Findings = append(out.Findings, reporting.Finding{RuleID: "INFRA_CONTROL", Level: "error", Title: c.ID, Message: c.Reason})
		}
	}
	_, err := reporting.WriteFormats(dir, []string{"junit", "html", "sarif"}, out)
	return err
}
