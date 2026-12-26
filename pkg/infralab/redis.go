package infralab

import (
	"encoding/json"
	"errors"
)

type redisTrial struct {
	Mode         string                     `json:"mode"`
	Fault        *bool                      `json:"fault"`
	Effects      int                        `json:"effects"`
	Verdict      string                     `json:"verdict"`
	Destination  string                     `json:"destination"`
	Fences       []*int                     `json:"fences"`
	Observations map[string]json.RawMessage `json:"observations"`
}

// Raw scalar values distinguish missing evidence from an observed null or zero.
func (r redisTrial) valid(id string) bool {
	phase := "baseline"
	if *r.Fault {
		phase = "fault"
	}
	if r.Destination != id+"-"+r.Mode+"-"+phase+".sqlite" {
		return false
	}
	duplicate := *r.Fault && r.Mode == "unsafe"
	want, verdict := 1, "passed"
	if duplicate {
		want, verdict = 2, "duplicate_refund"
	}
	if r.Effects != want || r.Verdict != verdict || len(r.Fences) != want {
		return false
	}
	for i, fence := range r.Fences {
		token := 0
		if id == "lease-expiry" {
			token = 1
			if *r.Fault && i == 0 {
				token = 2
			}
		}
		if fence == nil || *fence != token {
			return false
		}
	}
	o := r.Observations
	switch id {
	case "lease-expiry":
		second := "0"
		if *r.Fault {
			second = "2"
		}
		return string(o["first_token"]) == "1" && string(o["second_token"]) == second
	case "stale-cache", "eviction":
		value, delta := `"done"`, "0"
		if *r.Fault && id == "eviction" {
			value, delta = "null", "1"
		} else if *r.Fault {
			value = `"pending"`
		}
		return string(o["cache_value"]) == value && string(o["evicted_keys_delta"]) == delta
	case "connection-loss":
		ack, disconnected, recovered := `"OK"`, "false", "null"
		if *r.Fault {
			ack, disconnected = "null", "true"
			if r.Mode == "safe" {
				recovered = `"done"`
			}
		}
		return string(o["ack"]) == ack && string(o["disconnected"]) == disconnected && string(o["recovered_marker"]) == recovered
	}
	return false
}

// redisObservation validates the four controls for the selected case. Only
// fixed text reaches the report, never a value supplied by the lab.
func redisObservation(data []byte, id string) (string, error) {
	var proof struct {
		Version int `json:"version"`
		Cases   []struct {
			ID     string       `json:"id"`
			Status string       `json:"status"`
			Runs   []redisTrial `json:"runs"`
		} `json:"cases"`
	}
	if json.Unmarshal(data, &proof) != nil || proof.Version != 1 {
		return "", errors.New("invalid Redis report")
	}
	var trials []redisTrial
	for _, c := range proof.Cases {
		if c.ID != id {
			continue
		}
		if trials != nil || c.Status != "passed" || len(c.Runs) != 4 {
			return "", errors.New("invalid Redis control set")
		}
		trials = c.Runs
	}
	if trials == nil {
		return "", errors.New("missing Redis case")
	}
	type key struct {
		mode  string
		fault bool
	}
	seen := make(map[key]bool)
	for _, r := range trials {
		if r.Fault == nil || (r.Mode != "safe" && r.Mode != "unsafe") || !r.valid(id) {
			return "", errors.New("inconsistent Redis trial evidence")
		}
		k := key{r.Mode, *r.Fault}
		if seen[k] {
			return "", errors.New("duplicate Redis trial")
		}
		seen[k] = true
	}
	event := map[string]string{
		"lease-expiry":    "When the expired holder retried with token 1 after token 2",
		"stale-cache":     "When a stale read marked a completed refund as pending",
		"eviction":        "When Redis evicted the completion marker",
		"connection-loss": "When the connection closed before acknowledgement",
	}
	return event[id] + ", the safe worker left 1 refund and the unsafe worker left 2.", nil
}
