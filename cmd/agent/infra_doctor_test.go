package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestInfraDoctorScope(t *testing.T) {
	for _, tc := range []struct {
		labs, tools string
		sqlite      bool
	}{
		{"network", "", false},
		{"redis", "bash python3 docker", true},
		{"recovery", "go bash python3 docker", false},
		{"network,kubernetes", "bash python3 docker kubectl kind", false},
		{"", "go bash python3 docker kubectl kind", true},
	} {
		t.Run(tc.labs, func(t *testing.T) {
			args := []string{"--json"}
			if tc.labs != "" {
				args = append(args, "--labs", tc.labs)
			}
			var tools []string
			var out, stderr bytes.Buffer
			probe := func(tool string, args ...string) bool {
				tools = append(tools, tool)
				command := strings.Join(args, " ")
				switch tool {
				case "python3":
					if strings.Contains(command, "sqlite3") != tc.sqlite {
						t.Errorf("wrong Python probe %v", args)
					}
				case "docker", "kubectl", "kind":
					want := map[string]string{"docker": "info --format {{.OSType}}", "kubectl": "version --client", "kind": "version"}
					if command != want[tool] {
						t.Fatalf("unexpected operation %s %s", tool, command)
					}
				}
				return true
			}
			var report doctorReport
			if code := infraDoctor(args, &out, &stderr, probe); code != 0 || stderr.Len() != 0 ||
				json.Unmarshal(out.Bytes(), &report) != nil || report.Status != "passed" ||
				report.Checks == nil || len(report.Checks) != len(tools) || strings.Join(tools, " ") != tc.tools {
				t.Fatalf("code %d, tools %v, output %s, stderr %s", code, tools, &out, &stderr)
			}
		})
	}
}

func TestInfraDoctorFailures(t *testing.T) {
	var out, stderr bytes.Buffer
	probe := func(tool string, args ...string) bool { return tool != "docker" && tool != "python3" }
	if code := infraDoctor(nil, &out, &stderr, probe); code != 1 || !strings.Contains(out.String(), "SQLite") ||
		!strings.Contains(out.String(), "docker failed") || !strings.Contains(out.String(), "kind passed") {
		t.Fatalf("code %d, output %s", code, &out)
	}
	for _, args := range [][]string{{"--labs", "network,network"}, {"--labs", "unknown"}, {"--labs", ""}, {"extra"}} {
		if code := infraDoctor(args, &out, &stderr, func(string, ...string) bool {
			t.Fatal("probed on invalid input")
			return true
		}); code != 2 {
			t.Fatalf("%v returned %d", args, code)
		}
	}
	t.Setenv("PATH", t.TempDir())
	if doctorProbe("kind", "version") {
		t.Fatal("missing executable passed")
	}
	if code := runInfraDoctor([]string{"--labs", "network"}); code != 0 {
		t.Fatalf("network requires external tools, exit %d", code)
	}
}
