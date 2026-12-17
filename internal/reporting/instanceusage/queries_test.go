package instanceusage_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/b42labs/tally/internal/reporting/instanceusage"
)

// writeQueries writes a usage queries file and returns its path.
func writeQueries(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "usage-queries.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v, want nil", err)
	}
	return path
}

// validQueries is a file every rule accepts.
const validQueries = `
cpu: rate(cpu{cloud="{cloud}"}[15m]) / 1e9
memory: memory_usage{cloud="{cloud}"} / 1024
network: net{cloud="{cloud}"}
disk: disk{cloud="{cloud}"}
egress: out{cloud="{cloud}"}
`

func TestLoadQueries(t *testing.T) {
	t.Run("the empty path is the embedded file", func(t *testing.T) {
		got, err := instanceusage.LoadQueries("")
		if err != nil {
			t.Fatalf("LoadQueries() error = %v, want nil", err)
		}
		for _, tc := range []struct {
			key, expr string
			series    []string
		}{
			{"cpu", got.CPU, []string{"ceilometer_cpu_total"}},
			{"memory", got.Memory, []string{"ceilometer_memory_usage"}},
			{
				"network", got.Network,
				[]string{"ceilometer_network_incoming_bytes_total", "ceilometer_network_outgoing_bytes_total"},
			},
			{
				"disk", got.Disk,
				[]string{"ceilometer_disk_device_read_bytes_total", "ceilometer_disk_device_write_bytes_total"},
			},
			{"egress", got.Egress, []string{"ceilometer_network_outgoing_bytes_total"}},
		} {
			for _, series := range tc.series {
				if want := series + `{cloud="{cloud}"}`; !strings.Contains(tc.expr, want) {
					t.Errorf("the %s expression does not select %s:\n%s", tc.key, want, tc.expr)
				}
			}
			if got, want := strings.Count(tc.expr, "sum by (instance_id)"), len(tc.series); got != want {
				t.Errorf("the %s expression aggregates %d series by instance_id, want %d", tc.key, got, want)
			}
		}
	})

	t.Run("a path replaces the embedded file", func(t *testing.T) {
		got, err := instanceusage.LoadQueries(writeQueries(t, validQueries))
		if err != nil {
			t.Fatalf("LoadQueries() error = %v, want nil", err)
		}
		want := instanceusage.Queries{
			CPU:     `rate(cpu{cloud="{cloud}"}[15m]) / 1e9`,
			Memory:  `memory_usage{cloud="{cloud}"} / 1024`,
			Network: `net{cloud="{cloud}"}`,
			Disk:    `disk{cloud="{cloud}"}`,
			Egress:  `out{cloud="{cloud}"}`,
		}
		if got != want {
			t.Errorf("LoadQueries() = %+v, want %+v", got, want)
		}

		// A file written for a release without egress loads as it is.
		older := strings.Replace(validQueries, "egress: out{cloud=\"{cloud}\"}\n", "", 1)
		if got, err = instanceusage.LoadQueries(writeQueries(t, older)); err != nil {
			t.Fatalf("LoadQueries() without egress error = %v, want nil", err)
		}
		want.Egress = ""
		if got != want {
			t.Errorf("LoadQueries() without egress = %+v, want %+v", got, want)
		}
	})

	t.Run("a path that does not exist is an error", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing.yaml")
		_, err := instanceusage.LoadQueries(path)
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("LoadQueries() error = %v, want it to wrap fs.ErrNotExist", err)
		}
		if !strings.HasPrefix(err.Error(), path+": ") {
			t.Errorf("LoadQueries() error = %q, want it to start with the path", err)
		}
	})

	t.Run("a pattern matcher beside the placeholder is allowed", func(t *testing.T) {
		content := strings.Replace(validQueries, `net{cloud="{cloud}"}`,
			`net{cloud="{cloud}",device=~"tap[0-9a-f]{8}"}`, 1)
		if _, err := instanceusage.LoadQueries(writeQueries(t, content)); err != nil {
			t.Errorf("LoadQueries() error = %v, want nil", err)
		}
	})

	t.Run("a file the measurement cannot run is refused", func(t *testing.T) {
		// replaced swaps the disk line of the valid file for another.
		replaced := func(line string) string {
			return strings.Replace(validQueries, `disk: disk{cloud="{cloud}"}`, line, 1)
		}
		// egress swaps the optional line, which obeys the same rules when it is
		// there.
		egress := func(line string) string {
			return strings.Replace(validQueries, `egress: out{cloud="{cloud}"}`, line, 1)
		}
		const patternErr = "disk: the expression matches {cloud} with =~ or !~"

		tests := []struct {
			name, content, wantErr string
		}{
			{"an empty file", "", "cpu: the expression must be set"},
			{"a missing key", replaced(""), "disk: the expression must be set"},
			{"an empty expression", replaced(`disk: ""`), "disk: the expression must be set"},
			{"an expression of spaces", replaced(`disk: "  "`), "disk: the expression must be set"},
			{"an unknown key", validQueries + "gpu: gpu{cloud=\"{cloud}\"}\n", "field gpu not found"},
			{"a second document", validQueries + "---\n" + validQueries, "more than one document"},
			{"a file that is no YAML", "cpu: [", "parsing the usage queries"},
			{
				"another placeholder",
				replaced(`disk: disk{cloud="{cloud}",resource_id="{resource_id}"}`),
				"disk: the expression uses the unknown placeholder {resource_id}",
			},
			{"no placeholder", replaced(`disk: disk`), "disk: the expression must use {cloud}"},
			{"the cloud as a pattern", replaced(`disk: disk{cloud=~"{cloud}"}`), patternErr},
			{"the cloud as a refused pattern", replaced(`disk: disk{cloud!~"{cloud}"}`), patternErr},
			{"the cloud as a pattern in single quotes", replaced(`disk: disk{cloud=~'{cloud}'}`), patternErr},
			{"the cloud as a pattern in backticks", replaced("disk: disk{cloud=~`{cloud}`}"), patternErr},
			{
				"the cloud as a pattern behind a quantifier",
				replaced(`disk: disk{cloud=~"[0-9]{1,3}{cloud}"}`), patternErr,
			},
			{"an egress without a value", egress("egress:"), "egress: the expression must be set"},
			{"an egress of spaces", egress(`egress: "  "`), "egress: the expression must be set"},
			{"an egress without the placeholder", egress("egress: out"), "egress: the expression must use {cloud}"},
			{"an egress that is no text", egress("egress: [out]"), "egress: yaml: unmarshal errors"},
			{
				"an egress with the cloud as a pattern", egress(`egress: out{cloud=~"{cloud}"}`),
				"egress: the expression matches {cloud} with =~ or !~",
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				path := writeQueries(t, tc.content)
				_, err := instanceusage.LoadQueries(path)
				if err == nil {
					t.Fatalf("LoadQueries() error = nil, want %q", tc.wantErr)
				}
				if !strings.HasPrefix(err.Error(), path+": ") {
					t.Errorf("LoadQueries() error = %q, want it to start with the path", err)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("LoadQueries() error = %q, want it to contain %q", err, tc.wantErr)
				}
			})
		}
	})
}

// TestEmbeddedQueriesReadTheInstanceID holds every label_replace of the
// embedded file to reading the instance id out of the three forms Ceilometer
// writes a resource id in, and the two scaled expressions to their units.
func TestEmbeddedQueriesReadTheInstanceID(t *testing.T) {
	got, err := instanceusage.LoadQueries("")
	if err != nil {
		t.Fatalf("LoadQueries() error = %v, want nil", err)
	}
	const id = "0b7c6f0e-3c7b-4f0a-9a53-5f1f8f0c2d11"
	source := regexp.MustCompile(`"instance_id",\s*"\$1",\s*"resource_id",\s*"([^"]+)"`)
	for key, expr := range map[string]string{
		"cpu": got.CPU, "memory": got.Memory, "network": got.Network, "disk": got.Disk, "egress": got.Egress,
	} {
		t.Run(key, func(t *testing.T) {
			patterns := source.FindAllStringSubmatch(expr, -1)
			if len(patterns) == 0 || len(patterns) != strings.Count(expr, "label_replace(") {
				t.Fatalf("%d patterns over resource_id, want one per label_replace:\n%s", len(patterns), expr)
			}
			for _, p := range patterns {
				// label_replace anchors its pattern at both ends.
				re := regexp.MustCompile("^(?:" + p[1] + ")$")
				for _, resourceID := range []string{id, id + "-vda", "instance-0000002a-" + id + "-tap3f2a1b0c-9d"} {
					if m := re.FindStringSubmatch(resourceID); m == nil || m[1] != id {
						t.Errorf("the pattern reads %q out of %s, want %s", m, resourceID, id)
					}
				}
				if re.MatchString("instance-0000002a") {
					t.Error("the pattern matches a resource id without an instance id")
				}
			}
		})
	}
	if !strings.HasSuffix(strings.TrimSpace(got.CPU), "/ 1e9") {
		t.Errorf("the cpu expression does not turn nanoseconds into vCPUs:\n%s", got.CPU)
	}
	if !strings.HasSuffix(strings.TrimSpace(got.Memory), "/ 1024") {
		t.Errorf("the memory expression does not turn MiB into GiB:\n%s", got.Memory)
	}
}
