package infralab

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"infernosim/pkg/crashrecovery"
)

// Read only bounded regular files beneath the report root. A report never
// supplies a shell command, a driver address, or a path to open.
func readEvidence(dir, name string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	name = filepath.FromSlash(name)
	const limit = 1 << 20
	fi, err := root.Stat(name)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > limit {
		return nil, errors.New("missing or oversized infrastructure evidence")
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit {
		return nil, errors.New("cannot read infrastructure evidence")
	}
	return data, nil
}

// Verify recomputes the verdict for each passing group and compares the
// selected order, raw JSON hashes and observations. Hashes detect drift
// relative to a trusted summary. They do not authenticate the source.
func Verify(dir string) (Report, error) {
	var saved Report
	var p Plan
	if readJSON(dir, "plan.json", &p) != nil || readJSON(dir, "exploration.json", &saved) != nil {
		return Report{}, errors.New("cannot read the plan and exploration")
	}
	required, err := NewPlan(strings.Join(slices.Concat(p.Selected, p.Deferred), ","), p.Seed, p.Budget)
	if err != nil || p.Version != required.Version || !slices.Equal(p.Selected, required.Selected) || !slices.Equal(p.Deferred, required.Deferred) || !reflect.DeepEqual(p, saved.Plan) || saved.Status != "passed" {
		return Report{}, errors.New("expected a completed passing exploration and its original plan")
	}
	checked := Report{Plan: p, Cases: p.Cases(), Status: "passed"}
	if len(checked.Cases) == 0 || len(checked.Cases) != len(saved.Cases) {
		return Report{}, errors.New("incomplete case set")
	}
	for _, lab := range required.Selected {
		checkLab(&checked, lab, dir, nil)
	}
	for i, c := range checked.Cases {
		if c.Status != "passed" || !reflect.DeepEqual(c, saved.Cases[i]) {
			return Report{}, fmt.Errorf("inconsistent or missing evidence for %s", c.ID)
		}
	}
	return checked, nil
}

func recoveryObservation(name string) string {
	switch name {
	case crashrecovery.EarlyAck:
		return "Both consumers advanced to the sentinel. The safe worker committed one refund before acknowledgement and the unsafe worker lost the refund."
	case crashrecovery.NoCrash:
		return "Both workers recorded one refund and advanced the group offset to 1."
	case crashrecovery.BeforeCommit:
		return "The uncommitted write rolled back. Redelivery left one refund for each worker."
	case crashrecovery.AfterCommit:
		return "Redelivery after commit left one refund with the safe worker and two with the unsafe worker."
	case crashrecovery.LostDBResponse:
		return "PostgreSQL committed before the driver lost its receipt. Recovery left one safe refund and two unsafe refunds."
	case crashrecovery.LostResponse:
		return "Each worker made two HTTP requests after a lost receipt. The safe worker recorded one refund and the unsafe worker recorded two."
	}
	return ""
}
