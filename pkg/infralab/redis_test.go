package infralab

import (
	"encoding/json"
	"strings"
	"testing"
)

func redisProofForTest(t *testing.T, id string, observations [3]string) string {
	t.Helper()
	var runs []map[string]any
	for i, mode := range []string{"safe", "unsafe", "safe", "unsafe"} {
		phase, verdict, fences := "baseline", "passed", []int{0}
		if i >= 2 {
			phase = "fault"
		}
		if i == 3 {
			verdict = "duplicate_refund"
			fences = []int{0, 0}
		}
		if id == "lease-expiry" {
			fences = [][]int{{1}, {1}, {2}, {2, 1}}[i]
		}
		runs = append(runs, map[string]any{
			"mode": mode, "fault": i >= 2, "verdict": verdict, "fences": fences, "effects": len(fences),
			"destination":  id + "-" + mode + "-" + phase + ".sqlite",
			"observations": json.RawMessage(observations[max(i-1, 0)]),
		})
	}
	c := map[string]any{"id": id, "status": "passed", "runs": runs}
	data, err := json.Marshal(map[string]any{"version": 1, "status": "passed", "cases": []any{c}})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestRedisObservation(t *testing.T) {
	for _, tc := range []struct {
		id, baseline, fault, unsafe, corrupt string
	}{
		{"lease-expiry", `{"first_token":1,"second_token":0}`, `{"first_token":1,"second_token":2}`, "", `"second_token":2`},
		{"stale-cache", `{"cache_value":"done","evicted_keys_delta":0}`, `{"cache_value":"pending","evicted_keys_delta":0}`, "", `"cache_value":"pending"`},
		{"eviction", `{"cache_value":"done","evicted_keys_delta":0}`, `{"cache_value":null,"evicted_keys_delta":1}`, "", `"cache_value":null`},
		{"connection-loss", `{"ack":"OK","disconnected":false,"recovered_marker":null}`, `{"ack":null,"disconnected":true,"recovered_marker":"done"}`, `{"ack":null,"disconnected":true,"recovered_marker":null}`, `"recovered_marker":"done"`},
	} {
		t.Run(tc.id, func(t *testing.T) {
			unsafe := tc.unsafe
			if unsafe == "" {
				unsafe = tc.fault
			}
			data := redisProofForTest(t, tc.id, [3]string{tc.baseline, tc.fault, unsafe})
			msg, err := redisObservation([]byte(data), tc.id)
			if err != nil || !strings.Contains(msg, "1 refund") || !strings.Contains(msg, "left 2") {
				t.Fatalf("missing observation: %q %v", msg, err)
			}
			for before, after := range map[string]string{
				tc.corrupt:    `"private":"forged"`,
				`"effects":1`: `"effects":2`, `"effects":2`: `"effects":1`,
				`"fault":false`: `"fault":null`, `"verdict":"duplicate_refund"`: `"verdict":"passed"`,
				`"fences":[`: `"fences":[null,`, `"status":"passed"`: `"status":"invalid"`,
				`"runs":[`: `"runs":[{},`, `"version":1`: `"version":0`,
				"unsafe": "safe", "baseline.sqlite": "private.sqlite",
			} {
				bad := strings.ReplaceAll(data, before, after)
				msg, err := redisObservation([]byte(bad), tc.id)
				if err == nil || msg != "" || strings.Contains(err.Error(), "private") {
					t.Errorf("bad observation accepted or exposed after changing %s", before)
				}
			}
			if _, err := redisObservation([]byte(data), "absent"); err == nil {
				t.Error("missing case accepted")
			}
		})
	}
}
