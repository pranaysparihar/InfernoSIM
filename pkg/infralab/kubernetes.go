package infralab

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"
)

type podProof struct {
	Pod      string    `json:"pod"`
	UID      string    `json:"uid"`
	IP       string    `json:"ip"`
	Image    string    `json:"image_id"`
	Revision int       `json:"revision"`
	Started  time.Time `json:"started_at"`
	Hash     string    `json:"semantic_hash"`
}

var podUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func validKubeHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func (p podProof) valid() bool {
	_, err := netip.ParseAddr(p.IP)
	return err == nil && p.Pod != "" && podUID.MatchString(p.UID) && p.Image != "" &&
		p.Revision > 0 && !p.Started.IsZero() && validKubeHash(p.Hash)
}

type kubeControl struct {
	ID         string   `json:"id"`
	Status     string   `json:"status"`
	After      podProof `json:"after"`
	Ready      int      `json:"ready_during_rollout,omitempty"`
	Rollout    string   `json:"service_probe_during_rollout,omitempty"`
	Endpoints  *int     `json:"ready_endpoints_during_disruption,omitempty"`
	Direct     string   `json:"direct_pod_probe,omitempty"`
	Disruption string   `json:"service_probe_during_disruption,omitempty"`
}

type kubeProof struct {
	Status   string        `json:"status"`
	Image    string        `json:"image"`
	Incident string        `json:"incident_hash"`
	Baseline podProof      `json:"baseline"`
	Cases    []kubeControl `json:"cases"`
}

// All three checks run on one deployment. Validate the chain before describing
// any individual step, including the explicit zero observed during disruption.
func kubernetesObservation(data []byte, id string) (string, error) {
	var proof kubeProof
	if json.Unmarshal(data, &proof) != nil || proof.Status != "passed" || proof.Image == "" ||
		!validKubeHash(proof.Incident) || !proof.Baseline.valid() || len(proof.Cases) != 3 {
		return "", errors.New("incomplete Kubernetes evidence")
	}
	base := proof.Baseline
	for _, c := range proof.Cases {
		if c.Status != "passed" || !c.After.valid() || c.After.Image != base.Image || c.After.Hash != base.Hash {
			return "", errors.New("inconsistent Kubernetes pod proof")
		}
	}
	replacement, rollout, outage := proof.Cases[0], proof.Cases[1], proof.Cases[2]
	first, second := replacement.After, rollout.After
	if replacement.ID != "pod-replacement" || first.UID == base.UID || first.Pod == base.Pod ||
		!first.Started.After(base.Started) || first.Revision != base.Revision {
		return "", errors.New("pod replacement was not verified")
	}
	if rollout.ID != "rolling-update" || second.UID == first.UID || second.UID == base.UID ||
		second.Pod == first.Pod || !second.Started.After(first.Started) || second.Revision != first.Revision+1 ||
		rollout.Ready != 2 || rollout.Rollout != "passed" {
		return "", errors.New("rolling update was not verified")
	}
	if outage.ID != "service-disruption" || outage.After != second || outage.Endpoints == nil ||
		*outage.Endpoints != 0 || outage.Direct != "passed" || outage.Disruption != "unavailable" {
		return "", errors.New("Service disruption and recovery were not verified")
	}
	switch strings.TrimPrefix(id, "kubernetes/") {
	case "pod-replacement":
		return "A new pod served the same incident after the original pod was deleted.", nil
	case "rolling-update":
		return fmt.Sprintf("Both replicas were ready when the Service responded during the revision %d to %d rollout.", first.Revision, second.Revision), nil
	case "service-disruption":
		return "The Service recovered on the same healthy pod after an outage with no ready endpoints.", nil
	default:
		return "", errors.New("unknown Kubernetes case")
	}
}
